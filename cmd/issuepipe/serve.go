// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/readlimit"
	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/tesla"
	"github.com/marcelocantos/issuepipe/internal/webhook"
)

// serveArgs is the process boot: catalog, optional cold-start backfill, and
// the HTTP listener. main and the boot test both call serve so the test
// executes this order rather than a copied mux.
type serveArgs struct {
	ListenAddr    string
	Catalog       *store.Catalog
	WebhookSecret string
	GitHub        *auth.GitHub
	Runner        *backfill.Runner
	// BackfillLimit bounds RunForDiscovered. Zero means five minutes.
	BackfillLimit time.Duration
	// Cars is car.db, the Tesla telemetry Master (docs/tesla.md), and
	// CarToken the bearer secret its one replica presents.
	Cars     *tesla.Store
	CarToken string
	// ReadDeadline bounds how long a client may take to send a request body.
	// Zero means readlimit.Default.
	ReadDeadline time.Duration
}

type listener struct {
	Server  *http.Server
	BaseURL string
}

// serve binds the listener before backfill. A blocked or failing lister
// must not leave /health and /webhook/github unbound, and a list error
// is logged rather than fatal.
func serve(args serveArgs) (*listener, error) {
	ln, err := listen(args)
	if err != nil {
		return nil, err
	}
	if args.Runner != nil {
		go func() {
			if err := runBackfill(args); err != nil {
				log.Printf("backfill (non-fatal): %v", err)
			}
		}()
	}
	return ln, nil
}

func runBackfill(args serveArgs) error {
	limit := args.BackfillLimit
	if limit <= 0 {
		limit = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return args.Runner.RunForDiscovered(ctx)
}

func listen(args serveArgs) (*listener, error) {
	ln, err := net.Listen("tcp", args.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	readDeadline := args.ReadDeadline
	if readDeadline <= 0 {
		readDeadline = readlimit.Default
	}
	mux := http.NewServeMux()
	mux.Handle("/webhook/github", &webhook.Handler{
		Secret:  args.WebhookSecret,
		Catalog: args.Catalog,
	})
	mux.Handle("/v1/", &api.Handler{
		Catalog: args.Catalog,
		GitHub:  args.GitHub,
	})
	mux.HandleFunc(tesla.PublicKeyPath, tesla.PublicKey)
	if args.Cars != nil {
		mux.Handle("/v1/pipe/car", &tesla.PipeHandler{Store: args.Cars, Token: args.CarToken})
	}
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{
		// One body deadline for every route, 404s and early 401s included,
		// set only while a body is unread (see readlimit). Not ReadTimeout:
		// that runs from the request's first byte to the handler's end, so
		// it would cut the car pipe's and wait_after's long polls.
		Handler:           readlimit.Wrap(mux, readDeadline),
		ReadHeaderTimeout: 10 * time.Second,
		// Fly's proxy drops an idle connection at 60 s; a keep-alive one
		// that outlives that is dead weight. (No WriteTimeout: it too runs
		// from the request's start, and the long polls answer after up to
		// 60 s.)
		IdleTimeout: 90 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()
	return &listener{Server: srv, BaseURL: "http://" + ln.Addr().String()}, nil
}
