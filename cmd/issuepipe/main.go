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

	catalog, err := store.OpenCatalog(cfg.DataDir)
	if err != nil {
		log.Fatalf("catalog: %v", err)
	}
	defer catalog.Close()

	if cfg.BackfillOnStart && cfg.GitHubToken != "" {
		runner := &backfill.Runner{
			Catalog: catalog,
			Lister: &backfill.GitHubAppClient{
				BaseURL: cfg.GitHubAPI,
				Token: func(ctx context.Context, repoID int64) (string, error) {
					return cfg.GitHubToken, nil
				},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		if err := runner.RunForDiscovered(ctx); err != nil {
			log.Printf("backfill (non-fatal): %v", err)
		}
		cancel()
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
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("issuepipe listening on %s (data=%s)", cfg.ListenAddr, cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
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
    GET  /v1/repos/{id}       Alias for the issue export

The /v1 token may be given as "Authorization: Bearer <token>" or as an
X-GitHub-Token header. Webhook bodies are capped at 1 MiB (413 above that).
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
- GET /v1/repos/{id} — alias for the same export

Tokens arrive as "Authorization: Bearer <token>" or "X-GitHub-Token: <token>".

Unauthorized Masters are not listed and return 403 on export so bucket-hash
style leakage does not apply (per-repo DB isolation).

## Layout

- cmd/issuepipe — process entry
- internal/webhook — HMAC verify + upsert
- internal/store — per-repo SQLite + sqlpipe Master
- internal/auth — GitHub identity + repo scope
- internal/api — authorized export
- internal/backfill — cold-start list-issues poll

## Build and test

CGO_ENABLED=1 is mandatory (sqlpipe is a cgo binding over C++23). Run tests
with GOWORK=off when the checkout sits under a parent go.work that does not
list this module: GOWORK=off make test.
`
