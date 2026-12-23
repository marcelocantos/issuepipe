// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// Only GitHub's own rejection is 401: a replica may discard a token it is
// told is bad, so a failing or slow GitHub must say "retry".
func TestGitHubFailureIsNotUnauthorized(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth.BearerToken(r) == "ghp_revokedrevokedrevokedrev" {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		http.Error(w, "unicorn", http.StatusInternalServerError)
	}))
	defer gh.Close()
	cat, err := store.OpenCatalog(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	h := &api.Handler{Catalog: cat, GitHub: &auth.GitHub{BaseURL: gh.URL, HTTP: gh.Client()}}
	for tok, want := range map[string]int{
		"ghp_alicealicealicealicealiceal": http.StatusBadGateway,
		"ghp_revokedrevokedrevokedrev":    http.StatusUnauthorized,
		"short":                           http.StatusUnauthorized,
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Errorf("%s: status %d, want %d (%s)", tok, rr.Code, want, rr.Body.String())
		}
	}
}

// The access probes of one request are bounded as a whole; past the bound
// the replica is told to retry, and the probe's answer is cached for it.
func TestSlowProbesAnswerRetry(t *testing.T) {
	release := make(chan struct{})
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
		case "/user/repos":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}})
		default:
			<-release
			_, _ = w.Write([]byte("[]"))
		}
	}))
	defer gh.Close()
	defer close(release)
	cat, err := store.OpenCatalog(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	if _, err := cat.Get(100); err != nil {
		t.Fatal(err)
	}
	h := &api.Handler{Catalog: cat, GitHub: &auth.GitHub{BaseURL: gh.URL, HTTP: gh.Client()}, ProbeBudget: 200 * time.Millisecond}
	for _, path := range []string{"/v1/repos", "/v1/repos/100/issues"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer ghp_alicealicealicealicealiceal")
		rr := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" || !strings.Contains(rr.Body.String(), "retry") {
			t.Fatalf("%s: %d %q", path, rr.Code, rr.Body.String())
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("%s took %v", path, took)
		}
	}
}
