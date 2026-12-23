// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// gateLister blocks inside ListIssues so a test can observe the listener
// while backfill has not returned.
type gateLister struct {
	entered chan struct{}
	release chan struct{}
}

func (g *gateLister) ListIssues(ctx context.Context, _ int64) ([]store.Issue, error) {
	select {
	case <-g.entered:
	default:
		close(g.entered)
	}
	select {
	case <-g.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestHealthWhileBackfillBlocked(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	if _, err := cat.Get(7); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	type started struct {
		ln  *listener
		err error
	}
	done := make(chan started, 1)
	go func() {
		ln, err := serve(serveArgs{
			ListenAddr:    "127.0.0.1:0",
			Catalog:       cat,
			WebhookSecret: "sekrit",
			GitHub:        &auth.GitHub{BaseURL: "http://127.0.0.1:1"},
			Runner: &backfill.Runner{
				Catalog: cat,
				Lister:  &gateLister{entered: entered, release: release},
			},
		})
		done <- started{ln, err}
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("backfill did not call the lister")
	}

	var ln *listener
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		ln = res.ln
	case <-time.After(2 * time.Second):
		t.Fatal("/health stayed unbound while the lister was blocked")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ln.Server.Shutdown(ctx)
	})

	resp, err := http.Get(ln.BaseURL + "/health")
	if err != nil {
		t.Fatalf("GET /health while backfill blocked: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("health = %d %q", resp.StatusCode, body)
	}

	post, err := http.Post(ln.BaseURL+"/webhook/github", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /webhook/github while backfill blocked: %v", err)
	}
	_, _ = io.ReadAll(post.Body)
	_ = post.Body.Close()
	if post.StatusCode == http.StatusNotFound {
		t.Fatalf("webhook route is not bound (status %d)", post.StatusCode)
	}
}

// errDoneLister returns a list error and closes done so the test can
// observe the listener after that error has been reported.
type errDoneLister struct {
	done chan struct{}
}

func (e *errDoneLister) ListIssues(context.Context, int64) ([]store.Issue, error) {
	close(e.done)
	return nil, errors.New("list failed")
}

func TestServeAfterBackfillError(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	if _, err := cat.Get(7); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ln, err := serve(serveArgs{
		ListenAddr:    "127.0.0.1:0",
		Catalog:       cat,
		WebhookSecret: "sekrit",
		GitHub:        &auth.GitHub{BaseURL: "http://127.0.0.1:1"},
		Runner: &backfill.Runner{
			Catalog: cat,
			Lister:  &errDoneLister{done: done},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ln.Server.Shutdown(ctx)
	})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("lister did not return")
	}
	resp, err := http.Get(ln.BaseURL + "/health")
	if err != nil {
		t.Fatalf("GET /health after backfill error: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("health = %d %q", resp.StatusCode, body)
	}
}

// Every route, not just the ones that read a body, cuts a client that
// stalls mid-request: net/http drains the unread body of a handler that
// answered early, and without a deadline that drain never ends.
func TestEveryRouteCutsAStalledBody(t *testing.T) {
	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	ln, err := serve(serveArgs{
		ListenAddr:    "127.0.0.1:0",
		Catalog:       cat,
		WebhookSecret: "sekrit",
		GitHub:        &auth.GitHub{BaseURL: "http://127.0.0.1:1"},
		ReadDeadline:  300 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Server.Close() })
	addr := strings.TrimPrefix(ln.BaseURL, "http://")

	for _, c := range []struct{ method, path string }{
		{"POST", "/health"},
		{"POST", "/nowhere"},
		{"POST", "/v1/me"},
		{"GET", "/webhook/github"},
		{"POST", "/v1/pipe/car"},
		{"POST", "/.well-known/appspecific/com.tesla.3p.public-key.pem"},
	} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\nabc", c.method, c.path)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		start := time.Now()
		_, _ = io.ReadAll(conn) // returns when the server closes the connection
		if since := time.Since(start); since > 3*time.Second {
			t.Errorf("%s %s: connection held %v", c.method, c.path, since)
		}
		conn.Close()
	}
}
