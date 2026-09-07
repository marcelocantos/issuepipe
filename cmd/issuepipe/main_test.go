// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/config"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// flyHealthCheckTimeout mirrors fly.toml's [[services.http_checks]] timeout.
// A /health response slower than this marks the machine unhealthy and Fly
// restarts it, which re-runs backfill — the restart loop this test guards.
const flyHealthCheckTimeout = 2 * time.Second

// blockingLister stands in for a GitHub poll that is slow, paginated, or
// hitting a rate limit. It never completes on its own within the test.
type blockingLister struct {
	release chan struct{}
	started chan struct{}
}

func (b *blockingLister) ListIssues(ctx context.Context, repoID int64) ([]store.Issue, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil, ctx.Err()
}

// Boot backfill must not hold off the listener. With a token configured, a
// synchronous backfill means Fly's /health check times out on every machine
// cycle and restarts the machine mid-backfill, forever.
func TestHealthServesWhileBackfillRuns(t *testing.T) {
	lister := &blockingLister{release: make(chan struct{}), started: make(chan struct{})}
	defer close(lister.release)

	// Seed one on-disk repo so cold-start backfill has something to discover;
	// with an empty data dir it would return immediately and the test would
	// prove nothing.
	dataDir := t.TempDir()
	seed, err := store.OpenCatalog(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	const seedRepoID = 1
	if _, err := seed.Get(seedRepoID); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		ListenAddr:      "127.0.0.1:0",
		DataDir:         dataDir,
		WebhookSecret:   "test-secret",
		BackfillOnStart: true,
		GitHubToken:     "test-token",
	}

	type started struct {
		srv      *http.Server
		shutdown func()
		err      error
	}
	ready := make(chan started, 1)
	go func() {
		srv, shutdown, err := run(cfg, lister)
		ready <- started{srv, shutdown, err}
	}()

	var s started
	select {
	case s = <-ready:
	case <-time.After(flyHealthCheckTimeout):
		t.Fatalf("run did not return within %v: backfill is holding off the listener", flyHealthCheckTimeout)
	}
	if s.err != nil {
		t.Fatalf("run: %v", s.err)
	}
	defer s.shutdown()

	client := &http.Client{Timeout: flyHealthCheckTimeout}
	resp, err := client.Get("http://" + s.srv.Addr + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /health = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	// And the backfill really is running, not skipped: otherwise this test
	// would pass by doing no backfill at all.
	select {
	case <-lister.started:
	case <-time.After(flyHealthCheckTimeout):
		t.Error("backfill never started; the test would pass vacuously")
	}
}
