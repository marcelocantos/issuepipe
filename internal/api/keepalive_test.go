// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/readlimit"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// A request that outlives the server's read deadline (here a slow GitHub
// /user) must neither be cut itself nor leave its keep-alive connection
// cancelled: the replica's next request on it, a long poll, must wait.
// Before the fix the slow lookup failed with "context canceled" and every
// later request on the connection started cancelled.
func TestSlowLookupDoesNotPoisonTheConnection(t *testing.T) {
	cat, err := store.OpenCatalog(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	if _, err := cat.Get(100); err != nil {
		t.Fatal(err)
	}

	var slowOnce atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if !slowOnce.Swap(true) {
			time.Sleep(700 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}})
	})
	mux.HandleFunc("/repositories/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	h := &api.Handler{Catalog: cat, GitHub: &auth.GitHub{BaseURL: gh.URL, HTTP: gh.Client()}, MaxWait: time.Second}
	srv := httptest.NewServer(readlimit.Wrap(h, 200*time.Millisecond))
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}}
	t.Cleanup(client.CloseIdleConnections)

	call := func(path string) (int, time.Duration, bool) {
		var reused bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(c httptrace.GotConnInfo) { reused = c.Reused },
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer ghp_alicealicealicealicealiceal")
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode, time.Since(start), reused
	}

	if code, took, _ := call("/v1/me"); code != http.StatusOK {
		t.Fatalf("slow /v1/me: status %d after %v", code, took)
	}
	for i := 0; i < 2; i++ {
		code, took, reused := call("/v1/repos/100/issues?wait_after=0")
		if code != http.StatusOK || took < 800*time.Millisecond {
			t.Fatalf("long poll %d on reused conn %v: status %d after %v, want 200 after the 1 s wait", i+1, reused, code, took)
		}
		if !reused {
			t.Fatal("long poll did not reuse the connection; the test proves nothing")
		}
	}
}
