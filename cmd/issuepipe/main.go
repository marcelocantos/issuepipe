// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command issuepipe is a Fly-hosted sqlpipe Master that ingests GitHub
// issue webhooks into per-repo SQLite tables and serves an authorized
// Replica export API (🎯T31–T32).
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/config"
	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/tesla"
)

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	showHelp := flag.Bool("help", false, "print help and exit")
	showAgent := flag.Bool("help-agent", false, "print agent guide and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("issuepipe 0.6.0")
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
	if flag.Arg(0) == "connect" {
		if flag.NArg() != 2 {
			log.Fatal("usage: issuepipe connect owner/name")
		}
		if err := runConnect(flag.Arg(1)); err != nil {
			log.Fatalf("connect: %v", err)
		}
		return
	}
	if flag.Arg(0) == "local" {
		if err := runLocal(); err != nil {
			log.Fatalf("local: %v", err)
		}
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

	// Nothing about the Tesla path may take the webhook service down: each
	// failure here switches the car feed off, loudly, and serving goes on.
	for _, problem := range cfg.TeslaProblems {
		log.Printf("TESLA DISABLED (webhooks unaffected): %s", problem)
	}
	cars, err := tesla.OpenStore(cfg.DataDir)
	if err != nil {
		log.Printf("TESLA DISABLED (webhooks unaffected): car store: %v", err)
		cars = nil
	} else {
		defer cars.Close()
	}

	args := serveArgs{
		ListenAddr:    cfg.ListenAddr,
		Catalog:       catalog,
		WebhookSecret: cfg.WebhookSecret,
		GitHub: &auth.GitHub{
			BaseURL: cfg.GitHubAPI,
			// A token that has read one of these repositories is the owner's
			// (or a collaborator's): trusted past the lookup budgets, and
			// remembered by hash across restarts.
			Tracked:   catalog.Has,
			TrustFile: filepath.Join(cfg.DataDir, "auth-trusted.json"),
		},
		Cars:     cars,
		CarToken: cfg.CarPipeToken,
	}
	if cfg.BackfillOnStart && cfg.GitHubToken != "" {
		args.Runner = &backfill.Runner{
			Catalog: catalog,
			Lister: &backfill.GitHubAppClient{
				BaseURL: cfg.GitHubAPI,
				Token: func(ctx context.Context, repoID int64) (string, error) {
					return cfg.GitHubToken, nil
				},
			},
		}
	}
	ln, err := serve(args)
	if err != nil {
		log.Fatalf("serve: %v", err)
	}
	log.Printf("issuepipe listening on %s (data=%s)", ln.BaseURL, cfg.DataDir)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if cfg.TeslaCertPEM != "" && cars != nil {
		if err := startTelemetry(ctx, cfg.TeslaTelemetryAddr, cfg.TeslaCertPEM, cfg.TeslaKeyPEM, cfg.TeslaVINs, cfg.TeslaProxyProto, cfg.TeslaProxyPeers, cars); err != nil {
			log.Printf("TESLA DISABLED (webhooks unaffected): telemetry listener: %v", err)
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	stop()
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = ln.Server.Shutdown(shut)
}

// startTelemetry serves the cars' mutual-TLS stream on its own raw TCP
// port. A bad certificate or a busy port is an error the caller reports
// loudly: it must not stop the webhook service, so it is not fatal here.
// A listener that fails once it is running is logged the same way.
func startTelemetry(ctx context.Context, addr, certPEM, keyPEM string, allowed []string, proxyProto bool, proxyPeers []string, cars *tesla.Store) error {
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return fmt.Errorf("certificate: %w", err)
	}
	cas, err := tesla.TeslaClientCAs()
	if err != nil {
		return err
	}
	vins := make(map[string]bool, len(allowed))
	for _, v := range allowed {
		vins[v] = true
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	t := &tesla.Telemetry{Store: cars, VINs: vins, ClientCAs: cas, Certificate: cert, ProxyProtocol: proxyProto, ProxyPeers: proxyPeers}
	log.Printf("tesla telemetry listening on %s (%d cars allowed; %s)", addr, len(vins), t.Mode())
	go func() {
		if err := t.Serve(ctx, ln); err != nil {
			log.Printf("TESLA DISABLED (webhooks unaffected): telemetry listener stopped: %v", err)
		}
	}()
	return nil
}

const helpText = `issuepipe — Fly-hosted sqlpipe Master for GitHub issue webhooks

USAGE:
    issuepipe                 Start the HTTP server (Fly mode)
    issuepipe local           Follow the cloud relay into a local store and
                              serve /v1 on loopback (laptop mode)
    issuepipe connect owner/name
                              Ask the running daemon to link a repository:
                              webhook, readable set, backfill (POST /v1/connect)
    issuepipe --version
    issuepipe --help
    issuepipe --help-agent

LOCAL MODE ENVIRONMENT (issuepipe local):
    ISSUEPIPE_GCP_PROJECT     Required. GCP project with the Firestore relay
    ISSUEPIPE_FIRESTORE_DB    Firestore database (default issuepipe)
    ISSUEPIPE_HOME            Data directory (default ~/.local/share/issuepipe)
    ISSUEPIPE_LISTEN          Loopback bind (default 127.0.0.1:18761)
    ISSUEPIPE_TOKEN_FILE      Local bearer token, 0600 (default
                              ~/.config/issuepipe/local-token; created if missing)
    ISSUEPIPE_REPOS           Comma-separated repository ids /v1 may serve
    ISSUEPIPE_INGEST_URL      Cloud ingest URL; enables POST /v1/connect
    ISSUEPIPE_REPOS_FILE      Connected repositories (default
                              ~/.config/issuepipe/repos.json)
    ISSUEPIPE_SECRET_NAME     Secret Manager webhook secret (default
                              issuepipe-webhook-secret)
    ISSUEPIPE_GH_TOKEN_CMD    Prints a GitHub token (default "gh auth token")

FLY MODE ENVIRONMENT:
    LISTEN_ADDR               Bind address (default :8080)
    DATA_DIR                  Per-repo SQLite Master directory (default /data)
    GITHUB_WEBHOOK_SECRET     Required. HMAC secret for X-Hub-Signature-256
    GITHUB_TOKEN              Optional. Token for cold-start backfill poll
    GITHUB_API                API base (default https://api.github.com)
    BACKFILL_ON_START         true/false (default true)
    TESLA_TELEMETRY_ADDR      Car telemetry mTLS bind (default :8443)
    TESLA_TELEMETRY_CERT      Telemetry server certificate chain, PEM
    TESLA_TELEMETRY_KEY       Telemetry server private key, PEM
    TESLA_TELEMETRY_PROXY_PROTO  v2 when Fly sends a PROXY header (fly.toml)
    TESLA_TELEMETRY_PROXY_PEERS  Peers (CIDRs or addresses, comma separated) a
                              PROXY header is believed from (default: private,
                              loopback and link-local space)
    TESLA_VINS                Allowed cars, comma separated
    JEVONS_CAR_TOKEN          Bearer secret for POST /v1/pipe/car

Endpoints:
    POST /webhook/github      issues and issue_comment webhooks (HMAC)
    GET  /health              Liveness
    GET  /v1/me               Authenticated user (Bearer GitHub token)
    GET  /v1/repos            Authorized Master repo ids for the token
    GET  /v1/repos/{id}/issues  Issues with comments, revision and tombstones,
                              if the token may access the repo
    GET  /.well-known/appspecific/com.tesla.3p.public-key.pem
                              Tesla Fleet API app public key
    POST /v1/pipe/car         car.db sqlpipe exchange (Bearer JEVONS_CAR_TOKEN)
    TESLA_TELEMETRY_ADDR      Tesla Fleet Telemetry, raw TCP + mutual TLS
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
