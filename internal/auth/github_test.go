// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/auth"
)

func TestResolveAndIsolation(t *testing.T) {
	// Fake GitHub: token "alice" → user 1, repos {100, 200}
	// token "bob" → user 2, repos {200, 300}
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		switch auth.BearerToken(r) {
		case "ghp_alicealicealicealicealiceal":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
		case "ghp_bobbobbobbobbobbobbobbobbobb":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "login": "bob"})
		default:
			http.Error(w, "nope", http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		var repos []map[string]any
		switch auth.BearerToken(r) {
		case "ghp_alicealicealicealicealiceal":
			repos = []map[string]any{{"id": 100}, {"id": 200}}
		case "ghp_bobbobbobbobbobbobbobbobbobb":
			repos = []map[string]any{{"id": 200}, {"id": 300}}
		default:
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(repos)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TTL: 0}

	userA, idsA, err := g.Resolve(context.Background(), "ghp_alicealicealicealicealiceal")
	if err != nil {
		t.Fatal(err)
	}
	if userA.ID != 1 || userA.Login != "alice" {
		t.Fatalf("alice user: %+v", userA)
	}
	if _, ok := idsA[100]; !ok {
		t.Fatal("alice missing repo 100")
	}
	if _, ok := idsA[300]; ok {
		t.Fatal("alice must not see repo 300")
	}

	userB, idsB, err := g.Resolve(context.Background(), "ghp_bobbobbobbobbobbobbobbobbobb")
	if err != nil {
		t.Fatal(err)
	}
	if userB.ID != 2 {
		t.Fatalf("bob id=%d", userB.ID)
	}
	if _, ok := idsB[100]; ok {
		t.Fatal("bob must not see repo 100 (alice-only)")
	}
	if _, ok := idsB[300]; !ok {
		t.Fatal("bob missing 300")
	}

	// Isolation: alice cannot access 300; bob cannot access 100.
	ok, _, err := g.CanAccess(context.Background(), "ghp_alicealicealicealicealiceal", 300)
	if err != nil || ok {
		t.Fatalf("alice access 300: ok=%v err=%v", ok, err)
	}
	ok, _, err = g.CanAccess(context.Background(), "ghp_bobbobbobbobbobbobbobbobbobb", 100)
	if err != nil || ok {
		t.Fatalf("bob access 100: ok=%v err=%v", ok, err)
	}
	ok, _, err = g.CanAccess(context.Background(), "ghp_alicealicealicealicealiceal", 100)
	if err != nil || !ok {
		t.Fatalf("alice access 100: ok=%v err=%v", ok, err)
	}

	_, _, err = g.Resolve(context.Background(), "ghp_evilevilevilevilevil")
	if err == nil {
		t.Fatal("expected unauthorized")
	}
}

func TestBearerToken(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer tok123")
	if auth.BearerToken(r) != "tok123" {
		t.Fatal(auth.BearerToken(r))
	}
	// X-GitHub-Token is no longer a credential.
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2.Header.Set("X-GitHub-Token", "ghp_alicealicealicealicealiceal")
	if got := auth.BearerToken(r2); got != "" {
		t.Fatalf("X-GitHub-Token accepted: %q", got)
	}
}

// githubCounter is a fake GitHub that counts calls and rejects everything.
func githubCounter(t *testing.T, calls *atomic.Int64) *auth.GitHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client()}
}

func TestMalformedTokenNeverReachesGitHub(t *testing.T) {
	var calls atomic.Int64
	g := githubCounter(t, &calls)
	for _, tok := range []string{"evil", "a b c d e f g h i j k l m", strings.Repeat("a", 300), "ghp_ok\nbad0000000000000000"} {
		if _, _, err := g.Resolve(context.Background(), tok); !errors.Is(err, auth.ErrBadToken) {
			t.Fatalf("%q: err=%v", tok, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d GitHub calls for malformed tokens", n)
	}
}

func TestRejectedTokenIsRememberedByHash(t *testing.T) {
	var calls atomic.Int64
	g := githubCounter(t, &calls)
	tok := "ghp_rejectedrejectedrejected"
	for i := 0; i < 5; i++ {
		if _, _, err := g.Resolve(context.Background(), tok); err == nil {
			t.Fatal("expected unauthorized")
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d GitHub calls for 5 requests with one bad token, want 1", n)
	}
}

func TestConcurrentUncachedLookupsAreBounded(t *testing.T) {
	var inflight, peak atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		inflight.Add(-1)
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer srv.Close()
	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client()}

	var wg sync.WaitGroup
	var busy atomic.Int64
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := g.Resolve(context.Background(), fmt.Sprintf("ghp_flood%020d", i))
			if errors.Is(err, auth.ErrBusy) {
				busy.Add(1)
			}
		}(i)
	}
	time.Sleep(300 * time.Millisecond)
	close(release)
	wg.Wait()
	if peak.Load() > 8 {
		t.Fatalf("peak concurrent GitHub calls %d, want <= 8", peak.Load())
	}
	if busy.Load() == 0 {
		t.Fatal("no lookup was refused as busy")
	}
}

func TestCanReadIssuesProbesWithCallersToken(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/repositories/100/issues" && auth.BearerToken(r) == "ghp_alicealicealicealicealiceal" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv.Close()
	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if ok, err := g.CanReadIssues(ctx, "ghp_alicealicealicealicealiceal", 100); err != nil || !ok {
			t.Fatalf("alice/100: ok=%v err=%v", ok, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("probe not cached: %d calls", calls.Load())
	}
	if ok, err := g.CanReadIssues(ctx, "ghp_alicealicealicealicealiceal", 300); err != nil || ok {
		t.Fatalf("alice/300: ok=%v err=%v", ok, err)
	}
	if ok, err := g.CanReadIssues(ctx, "ghp_bobbobbobbobbobbobbobbobbobb", 100); err != nil || ok {
		t.Fatalf("bob/100: ok=%v err=%v", ok, err)
	}
}
