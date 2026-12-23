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

	userA, idsA, err := g.Resolve(context.Background(), "ghp_alicealicealicealicealiceal", "")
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

	userB, idsB, err := g.Resolve(context.Background(), "ghp_bobbobbobbobbobbobbobbobbobb", "")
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
	ok, _, err := g.CanAccess(context.Background(), "ghp_alicealicealicealicealiceal", "", 300)
	if err != nil || ok {
		t.Fatalf("alice access 300: ok=%v err=%v", ok, err)
	}
	ok, _, err = g.CanAccess(context.Background(), "ghp_bobbobbobbobbobbobbobbobbobb", "", 100)
	if err != nil || ok {
		t.Fatalf("bob access 100: ok=%v err=%v", ok, err)
	}
	ok, _, err = g.CanAccess(context.Background(), "ghp_alicealicealicealicealiceal", "", 100)
	if err != nil || !ok {
		t.Fatalf("alice access 100: ok=%v err=%v", ok, err)
	}

	_, _, err = g.Resolve(context.Background(), "ghp_evilevilevilevilevil", "")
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
		if _, _, err := g.Resolve(context.Background(), tok, ""); !errors.Is(err, auth.ErrBadToken) {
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
		if _, _, err := g.Resolve(context.Background(), tok, ""); err == nil {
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
			_, _, err := g.Resolve(context.Background(), fmt.Sprintf("ghp_flood%020d", i), "")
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

// fakeOwnerGitHub accepts tokens starting "ghp_owner" and lets a test hold
// every other token's lookup until release is closed.
func fakeOwnerGitHub(t *testing.T, release chan struct{}, started *atomic.Int64) *auth.GitHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(auth.BearerToken(r), "ghp_owner") {
			if r.URL.Path == "/user" {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "owner"})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}})
			return
		}
		started.Add(1)
		<-release
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TTL: 20 * time.Millisecond,
		Tracked: func(id int64) bool { return id == 100 }}
}

func TestEightFakeTokenLookupsDoNotLockOutTheOwner(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int64
	g := fakeOwnerGitHub(t, release, &started)
	owner := "ghp_ownerownerownerownerowner"
	if _, _, err := g.Resolve(context.Background(), owner, ""); err != nil {
		t.Fatal(err)
	}
	// Reading a tracked repository makes the owner's token trusted.
	if ok, err := g.CanReadIssues(context.Background(), owner, 100); err != nil || !ok {
		t.Fatalf("owner probe: ok=%v err=%v", ok, err)
	}
	time.Sleep(40 * time.Millisecond) // the owner's cache entry is now expired

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _ = g.Resolve(context.Background(), fmt.Sprintf("ghp_fake%020d", i), "")
		}(i)
	}
	defer func() { close(release); wg.Wait() }()
	for started.Load() < 8 {
		time.Sleep(5 * time.Millisecond)
	}
	// All eight shared slots are held by strangers.
	if _, _, err := g.Resolve(context.Background(), "ghp_fake00000000000000009999", ""); !errors.Is(err, auth.ErrBusy) {
		t.Fatalf("a ninth stranger: err=%v, want ErrBusy", err)
	}
	user, ids, err := g.Resolve(context.Background(), owner, "")
	if err != nil || user.Login != "owner" {
		t.Fatalf("owner locked out: %+v %v", user, err)
	}
	if _, ok := ids[100]; !ok {
		t.Fatal("owner lost repo 100")
	}
	if ok, err := g.CanReadIssues(context.Background(), owner, 100); err != nil || !ok {
		t.Fatalf("owner probe: ok=%v err=%v", ok, err)
	}
}

// With every slot it may use held, a remembered success is still answered
// from its expired cache entry.
func TestExpiredSuccessServedWhenNoSlotIsFree(t *testing.T) {
	var held atomic.Int64
	hold := make(chan struct{})
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "u"})
			return
		}
		if r.URL.Path == "/user/repos" {
			select {
			case <-block:
				held.Add(1)
				<-hold
			default:
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 7}})
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TTL: 10 * time.Millisecond}
	const n = 9 // the 8 shared slots, plus one more
	toks := make([]string, n)
	for i := range toks {
		toks[i] = fmt.Sprintf("ghp_known%020d", i)
		if _, _, err := g.Resolve(context.Background(), toks[i], ""); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(30 * time.Millisecond)
	close(block) // from now on a lookup blocks in /user/repos
	var wg sync.WaitGroup
	for _, tk := range toks[:n-1] {
		wg.Add(1)
		go func(tk string) { defer wg.Done(); _, _, _ = g.Resolve(context.Background(), tk, "") }(tk)
	}
	defer func() { close(hold); wg.Wait() }()
	for held.Load() < n-1 {
		time.Sleep(5 * time.Millisecond)
	}
	user, ids, err := g.Resolve(context.Background(), toks[n-1], "")
	if err != nil || user.Login != "u" {
		t.Fatalf("expired success not served: %+v %v", user, err)
	}
	if _, ok := ids[7]; !ok {
		t.Fatal("stale entry lost its repository set")
	}
}

func TestUnknownTokenFailuresAreBoundedOverTime(t *testing.T) {
	var calls atomic.Int64
	g := githubCounter(t, &calls)
	var busy int
	for i := 0; i < 100; i++ {
		_, _, err := g.Resolve(context.Background(), fmt.Sprintf("ghp_stranger%020d", i), "")
		if errors.Is(err, auth.ErrBusy) {
			busy++
		}
	}
	if n := calls.Load(); n > 10 {
		t.Fatalf("%d GitHub calls from 100 distinct fake tokens from one address, want <= 10", n)
	}
	if busy == 0 {
		t.Fatal("no unknown token was refused after the failure budget")
	}
}

func TestProbeThrottleIsNotNoAccess(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/repositories/1/issues": // primary rate limit
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, "rate limited", http.StatusForbidden)
		case "/repositories/2/issues": // secondary limit
			w.Header().Set("Retry-After", "30")
			http.Error(w, "abuse", http.StatusForbidden)
		case "/repositories/3/issues": // a real refusal
			http.Error(w, "no", http.StatusForbidden)
		}
	}))
	defer srv.Close()
	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client()}
	tok := "ghp_throttlethrottlethrottle"
	for _, id := range []int64{1, 2} {
		if ok, err := g.CanReadIssues(context.Background(), tok, id); err == nil || ok {
			t.Fatalf("repo %d: ok=%v err=%v, want an error", id, ok, err)
		}
	}
	if ok, err := g.CanReadIssues(context.Background(), tok, 3); err != nil || ok {
		t.Fatalf("plain 403: ok=%v err=%v, want no access", ok, err)
	}
}
