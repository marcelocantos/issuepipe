// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command ingest is the cloud side of the issuepipe relay: GitHub delivers
// webhooks to it, and it appends each verified delivery to Firestore for the
// laptop daemon (issuepipe local) to pick up. It runs on Cloud Run and
// scales to zero between deliveries. It has no cgo dependencies.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/marcelocantos/issuepipe/internal/readlimit"
	"github.com/marcelocantos/issuepipe/internal/relay"
)

func main() {
	secret := os.Getenv("GITHUB_WEBHOOK_SECRET")
	project := os.Getenv("ISSUEPIPE_GCP_PROJECT")
	database := envOr("ISSUEPIPE_FIRESTORE_DB", "issuepipe")
	if secret == "" || project == "" {
		log.Fatal("GITHUB_WEBHOOK_SECRET and ISSUEPIPE_GCP_PROJECT are required")
	}
	retention := relay.DefaultRetention
	if v := os.Getenv("ISSUEPIPE_RETENTION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			log.Fatalf("ISSUEPIPE_RETENTION: %q is not a positive duration", v)
		}
		retention = d
	}

	ctx := context.Background()
	client, err := firestore.NewClientWithDatabase(ctx, project, database)
	if err != nil {
		log.Fatalf("firestore: %v", err)
	}
	defer client.Close()

	srv := &http.Server{
		Addr: ":" + envOr("PORT", "8080"),
		Handler: readlimit.Wrap(&relay.Ingest{
			Secret:    secret,
			Sink:      &relay.FirestoreSink{Client: client},
			Retention: retention,
		}, readlimit.Default),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Printf("ingest listening on %s (project=%s database=%s retention=%s)", srv.Addr, project, database, retention)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
