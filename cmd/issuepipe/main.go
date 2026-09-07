// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command issuepipe is a Fly-hosted sqlpipe Master that ingests GitHub
// issue webhooks into per-repo SQLite tables and serves an authorized
// Replica export API (🎯T31–T32).
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/config"
	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/webhook"
)

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	showHelp := flag.Bool("help", false, "print help and exit")
	showAgent := flag.Bool("help-agent", false, "print agent guide and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("issuepipe 0.2.0")
		return
	}
	if *showHelp {
		fmt.Print(helpText)
		return
	}
	if *showAgent {
		fmt.Print(agentGuide)
		return
	}

	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	srv, shutdown, err := run(cfg, nil)
	if err != nil {
		log.Fatalf("start: %v", err)
	}
	log.Printf("issuepipe listening on %s (data=%s)", srv.Addr, cfg.DataDir)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	shutdown()
}

// backfillTimeout bounds the cold-start GitHub poll. It is generous because
// the poll is paginated over every discovered repo, and non-fatal either way:
// steady-state delivery is webhook-driven.
const backfillTimeout = 5 * time.Minute

// shutdownGrace is how long in-flight requests get to finish on SIGTERM.
const shutdownGrace = 10 * time.Second

// run wires up the process and returns the running server plus a shutdown
// func. It exists as a seam so the boot ordering can be tested: `main` itself
// is untestable, and the ordering is the thing that matters here.
//
// Pass a non-nil lister to substitute for the GitHub client.
func run(cfg config.Config, lister backfill.IssueLister) (*http.Server, func(), error) {
	catalog, err := store.OpenCatalog(cfg.DataDir)
	if err != nil {
		// The one condition where refusing to serve is correct: without the
		// catalog every endpoint would answer wrongly.
		return nil, nil, fmt.Errorf("catalog: %w", err)
	}

	gh := &auth.GitHub{BaseURL: cfg.GitHubAPI}
	mux := http.NewServeMux()
	mux.Handle("/webhook/github", &webhook.Handler{
		Secret:  cfg.WebhookSecret,
		Catalog: catalog,
	})
	// Strip /v1 prefix is handled inside Handler by expecting full path /v1/...
	// Mount with a prefix stripper so Handler sees /v1/...
	mux.Handle("/v1/", http.StripPrefix("", &api.Handler{
		Catalog: catalog,
		GitHub:  gh,
	}))
	// Unconditional on backfill state: fly.toml points its restart-triggering
	// http_check at /health, so making it wait on boot work is what turns a
	// machine cycle into a restart loop. A readiness distinction, if ever
	// wanted, belongs on a separate /ready.
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// Bind before returning so a port clash is an error, not a silent
	// background log line, and so the caller can read the resolved address.
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		catalog.Close()
		return nil, nil, fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	// Backfill only after the listener is up. It is a reconcile poll over
	// every discovered repo and can take minutes; running it before the bind
	// leaves Fly's /health check unanswered, and Fly restarts the machine,
	// which starts the backfill over — a restart loop, not a slow start.
	cancelBackfill := func() {}
	if cfg.BackfillOnStart && (lister != nil || cfg.GitHubToken != "") {
		if lister == nil {
			lister = &backfill.GitHubAppClient{
				BaseURL: cfg.GitHubAPI,
				Token: func(ctx context.Context, repoID int64) (string, error) {
					return cfg.GitHubToken, nil
				},
			}
		}
		runner := &backfill.Runner{Catalog: catalog, Lister: lister}
		ctx, cancel := context.WithTimeout(context.Background(), backfillTimeout)
		cancelBackfill = cancel
		go func() {
			defer cancel()
			if err := runner.RunForDiscovered(ctx); err != nil {
				log.Printf("backfill (non-fatal): %v", err)
			}
		}()
	}

	shutdown := func() {
		cancelBackfill()
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = srv.Shutdown(ctx)
		catalog.Close()
	}
	return srv, shutdown, nil
}

const helpText = `issuepipe — Fly-hosted sqlpipe Master for GitHub issue webhooks

USAGE:
    issuepipe                 Start the HTTP server
    issuepipe --version
    issuepipe --help
    issuepipe --help-agent

ENVIRONMENT:
    LISTEN_ADDR               Bind address (default :8080)
    DATA_DIR                  Per-repo SQLite Master directory (default /data)
    GITHUB_WEBHOOK_SECRET     Required. HMAC secret for X-Hub-Signature-256
    GITHUB_TOKEN              Optional. Token for cold-start backfill poll
    GITHUB_API                API base (default https://api.github.com)
    BACKFILL_ON_START         true/false (default true)

Endpoints:
    POST /webhook/github      Issue webhooks (HMAC)
    GET  /health              Liveness
    GET  /v1/me               Authenticated user (Bearer GitHub token)
    GET  /v1/repos            Authorized Master repo ids for the token
    GET  /v1/repos/{id}/issues  Issue export if token may access repo
`

const agentGuide = `# issuepipe agent guide

issuepipe is the Fly Master for bullseye's GitHub-issues path (🎯T31–T32):
webhooks fill per-repo sqlpipe Masters; Replicas authenticate with a
GitHub user access token (PAT or App user-to-server). Authorization is
delegated to GitHub via GET /user and GET /user/repos — no local ACLs.

## Replica surface (documented converge equivalent)

Bearer GitHub token required:

- GET /v1/me
- GET /v1/repos — intersection of Masters on disk and token-accessible repos
- GET /v1/repos/{id}/issues — full issue table export; 403 if not authorized

Unauthorized Masters are not listed and return 403 on export so bucket-hash
style leakage does not apply (per-repo DB isolation).

## Layout

- cmd/issuepipe — process entry
- internal/webhook — HMAC verify + upsert
- internal/store — per-repo SQLite + sqlpipe Master
- internal/auth — GitHub identity + repo scope
- internal/api — authorized export
- internal/backfill — cold-start list-issues poll
`
