// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package auth_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/auth"
)

const ownerTok = "ghp_ownerownerownerownerowner"

// ownerGitHub accepts tokens starting "ghp_owner" (user 1, repos 100 and
// 101, both readable) and "ghp_valid" (user 2, its own repos 200 and 201);
// everything else is a 401. While hold is open, lookups for tokens with
// prefix holdPrefix block.
type ownerGitHub struct {
	srv        *httptest.Server
	hold       chan struct{}
	holdPrefix string
	held       atomic.Int64
	userCalls  atomic.Int64
	probeCalls atomic.Int64
}

func newOwnerGitHub(t *testing.T) *ownerGitHub {
	t.Helper()
	f := &ownerGitHub{hold: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := auth.BearerToken(r)
		if f.holdPrefix != "" && strings.HasPrefix(tok, f.holdPrefix) {
			f.held.Add(1)
			<-f.hold
		}
		if r.URL.Path == "/user" {
			f.userCalls.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/repositories/") {
			f.probeCalls.Add(1)
		}
		var id int
		var repos []int
		switch {
		case strings.HasPrefix(tok, "ghp_owner"):
			id, repos = 1, []int{100, 101}
		case strings.HasPrefix(tok, "ghp_valid"):
			id, repos = 2, []int{200, 201}
		default:
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "login": fmt.Sprint("user", id)})
		case r.URL.Path == "/user/repos":
			var out []map[string]any
			for _, rid := range repos {
				out = append(out, map[string]any{"id": rid})
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			for _, rid := range repos {
				if r.URL.Path == fmt.Sprintf("/repositories/%d/issues", rid) {
					_, _ = w.Write([]byte("[]"))
					return
				}
			}
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		select {
		case <-f.hold:
		default:
			close(f.hold)
		}
		f.srv.Close()
	})
	return f
}

// tracked100 is a Master holding repositories 100 and 101.
func tracked100(id int64) bool { return id == 100 || id == 101 }

func (f *ownerGitHub) client(trustFile string) *auth.GitHub {
	return &auth.GitHub{BaseURL: f.srv.URL, HTTP: f.srv.Client(), Tracked: tracked100, TrustFile: trustFile}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Round 2 had one global 401 budget: 30 fake tokens a minute and every
// token not in the in-memory cache got ErrBusy, the owner's included after a
// deploy, restart or laptop sleep. Now a token that has read a tracked
// repository is trusted, the trust survives a restart (by hash), and the
// budget is per client address with only a backstop overall.
func TestColdOwnerAfterRestartIsNotLockedOutByAFailureFlood(t *testing.T) {
	gh := newOwnerGitHub(t)
	file := filepath.Join(t.TempDir(), "trusted.json")
	before := gh.client(file)
	ctx := context.Background()
	if _, _, err := before.Resolve(ctx, ownerTok, "203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	if ok, err := before.CanReadIssues(ctx, ownerTok, 100); err != nil || !ok {
		t.Fatalf("owner probe: ok=%v err=%v", ok, err)
	}

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("trust not saved: %v", err)
	}
	sum := sha256.Sum256([]byte(ownerTok))
	if !strings.Contains(string(raw), hex.EncodeToString(sum[:])) || strings.Contains(string(raw), ownerTok) {
		t.Fatalf("trust file must hold the token's hash and never the token: %s", raw)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Fatalf("trust file mode %v", st.Mode().Perm())
	}

	// A restart: nothing cached.
	after := gh.client(file)
	// Strangers burn the overall budget from many addresses, and the
	// owner's own address's budget too (a shared NAT, or a spoofer).
	for i := 0; i < 200; i++ {
		_, _, _ = after.Resolve(ctx, fmt.Sprintf("ghp_fake%020d", i), fmt.Sprintf("198.51.100.%d", i%20))
	}
	for i := 0; i < 20; i++ {
		_, _, _ = after.Resolve(ctx, fmt.Sprintf("ghp_near%020d", i), "203.0.113.7")
	}
	if _, _, err := after.Resolve(ctx, "ghp_another0000000000000", "203.0.113.7"); !errors.Is(err, auth.ErrBusy) {
		t.Fatalf("an unknown token after the flood: err=%v, want ErrBusy (else the test proves nothing)", err)
	}
	user, ids, err := after.Resolve(ctx, ownerTok, "203.0.113.7")
	if err != nil || user.ID != 1 {
		t.Fatalf("cold owner locked out after restart: %+v %v", user, err)
	}
	if _, ok := ids[100]; !ok {
		t.Fatalf("owner repos %v", ids)
	}
}

// One address using up its 401s does not cost another address anything, and
// the refusal says which limit it hit.
func TestFailureBudgetIsPerAddress(t *testing.T) {
	gh := newOwnerGitHub(t)
	g := gh.client("")
	ctx := context.Background()
	var busy error
	for i := 0; i < 15; i++ {
		_, _, err := g.Resolve(ctx, fmt.Sprintf("ghp_fake%020d", i), "198.51.100.1")
		if errors.Is(err, auth.ErrBusy) {
			busy = err
		}
	}
	if busy == nil || !strings.Contains(busy.Error(), "from this address") {
		t.Fatalf("flooding address: busy=%v, want a per-address refusal", busy)
	}
	if _, _, err := g.Resolve(ctx, "ghp_fake_other_address_000", "198.51.100.2"); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("another address: err=%v, want GitHub's own 401", err)
	}
}

// The reserved slots are for tokens that have read a repository this Master
// tracks. Any GitHub account can be valid; one reading only its own
// repositories gets the shared slots like a stranger.
func TestReservedSlotsAreForTokensThatReadATrackedRepo(t *testing.T) {
	gh := newOwnerGitHub(t)
	gh.holdPrefix = "ghp_fake"
	g := gh.client("")
	ctx := context.Background()
	valid := "ghp_validvalidvalidvalidval"
	if ok, err := g.CanReadIssues(ctx, valid, 200); err != nil || !ok {
		t.Fatalf("valid account, own repo: ok=%v err=%v", ok, err)
	}
	if ok, err := g.CanReadIssues(ctx, ownerTok, 100); err != nil || !ok {
		t.Fatalf("owner: ok=%v err=%v", ok, err)
	}
	// Strangers hold every shared slot.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _ = g.Resolve(ctx, fmt.Sprintf("ghp_fake%020d", i), fmt.Sprintf("198.51.100.%d", i))
		}(i)
	}
	waitFor(t, "8 held lookups", func() bool { return gh.held.Load() == 8 })
	defer func() { close(gh.hold); wg.Wait() }()

	if _, err := g.CanReadIssues(ctx, valid, 201); !errors.Is(err, auth.ErrBusy) || !strings.Contains(err.Error(), "slots") {
		t.Fatalf("untrusted valid account got a reserved slot: err=%v", err)
	}
	if ok, err := g.CanReadIssues(ctx, ownerTok, 101); err != nil || !ok {
		t.Fatalf("trusted owner kept off the reserved slots: ok=%v err=%v", ok, err)
	}
}

// Concurrent lookups of one key make one GitHub call between them.
func TestConcurrentLookupsOfOneKeyShareOneCall(t *testing.T) {
	gh := newOwnerGitHub(t)
	gh.holdPrefix = "ghp_valid"
	g := gh.client("")
	ctx := context.Background()
	tok := "ghp_validvalidvalidvalidval"
	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if u, _, err := g.Resolve(ctx, tok, "198.51.100.1"); err != nil || u.ID != 2 {
				failed.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			if ok, err := g.CanReadIssues(ctx, tok, 200); err != nil || !ok {
				failed.Add(1)
			}
		}()
	}
	waitFor(t, "the first lookups to reach GitHub", func() bool { return gh.held.Load() >= 2 })
	time.Sleep(50 * time.Millisecond) // let every caller join
	close(gh.hold)
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d callers failed", failed.Load())
	}
	if u, p := gh.userCalls.Load(), gh.probeCalls.Load(); u != 1 || p != 1 {
		t.Fatalf("GitHub /user calls %d, probe calls %d; want 1 each", u, p)
	}
}

// One untrusted token cannot hold more than two lookups at once, however
// many repositories it asks about; other tokens still get slots.
func TestOneTokenHoldsAtMostTwoLookups(t *testing.T) {
	gh := newOwnerGitHub(t)
	gh.holdPrefix = "ghp_valid"
	g := gh.client("")
	ctx := context.Background()
	tok := "ghp_validvalidvalidvalidval"
	var wg sync.WaitGroup
	var busy atomic.Int64
	var busyErr atomic.Value
	for id := int64(300); id < 306; id++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			if _, err := g.CanReadIssues(ctx, tok, id); errors.Is(err, auth.ErrBusy) {
				busy.Add(1)
				busyErr.Store(err)
			}
		}(id)
	}
	waitFor(t, "four refusals", func() bool { return busy.Load() == 4 })
	if n := gh.held.Load(); n != 2 {
		t.Fatalf("%d lookups in flight for one token, want 2", n)
	}
	if err := busyErr.Load().(error); !strings.Contains(err.Error(), "this token") {
		t.Fatalf("refusal does not name its cause: %v", err)
	}
	if ok, err := g.CanReadIssues(ctx, ownerTok, 100); err != nil || !ok {
		t.Fatalf("another token: ok=%v err=%v", ok, err)
	}
	close(gh.hold)
	wg.Wait()
}

// A caller that gives up does not leave its own cancellation cached: the
// lookup finishes regardless and its real answer is what the next caller
// gets, without asking GitHub again.
func TestCallerCancellationIsNotCached(t *testing.T) {
	gh := newOwnerGitHub(t)
	gh.holdPrefix = "ghp_valid"
	g := gh.client("")
	tok := "ghp_validvalidvalidvalidval"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := g.CanReadIssues(ctx, tok, 200)
		done <- err
	}()
	waitFor(t, "the probe to reach GitHub", func() bool { return gh.held.Load() == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: err=%v", err)
	}
	close(gh.hold)
	waitFor(t, "the probe to finish", func() bool { return gh.probeCalls.Load() == 1 })
	time.Sleep(20 * time.Millisecond)
	if ok, err := g.CanReadIssues(context.Background(), tok, 200); err != nil || !ok {
		t.Fatalf("after a cancelled caller: ok=%v err=%v", ok, err)
	}
	if n := gh.probeCalls.Load(); n != 1 {
		t.Fatalf("%d probe calls, want the one that finished in the background", n)
	}
}

// A slow GitHub cannot hold a lookup (and its slot) for longer than
// LookupTimeout, however many pages /user/repos has.
func TestLookupIsBoundedOverall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "u"})
			return
		}
		time.Sleep(30 * time.Millisecond) // every page slow, and always full
		page := make([]map[string]any, 100)
		for i := range page {
			page[i] = map[string]any{"id": i}
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()
	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client(), LookupTimeout: 300 * time.Millisecond}
	start := time.Now()
	_, _, err := g.Resolve(context.Background(), "ghp_manyreposmanyreposmany", "")
	if err == nil || errors.Is(err, auth.ErrUnauthorized) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v, want a deadline error that is not a 401", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("lookup ran %v", took)
	}
}

// GitHub's 401 always wins: once a token is rejected, neither a failing
// GitHub nor full slots bring back its earlier success, and its trust ends.
func TestRejectionWinsOverARememberedSuccess(t *testing.T) {
	var mode atomic.Int64 // 0 ok, 1 reject, 2 server error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		case 2:
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "u"})
		case "/user/repos":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}})
		default:
			_, _ = w.Write([]byte("[]"))
		}
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "trusted.json")
	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TTL: 10 * time.Millisecond, Tracked: tracked100, TrustFile: file}
	ctx := context.Background()
	if _, _, err := g.Resolve(ctx, ownerTok, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := g.CanReadIssues(ctx, ownerTok, 100); err != nil || !ok {
		t.Fatal(ok, err)
	}
	time.Sleep(20 * time.Millisecond)
	mode.Store(1)
	if _, _, err := g.Resolve(ctx, ownerTok, ""); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("revoked token: err=%v", err)
	}
	mode.Store(2)
	if _, _, err := g.Resolve(ctx, ownerTok, ""); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("revoked token while GitHub fails: err=%v, want the 401 still", err)
	}
	raw, _ := os.ReadFile(file)
	sum := sha256.Sum256([]byte(ownerTok))
	if strings.Contains(string(raw), hex.EncodeToString(sum[:])) {
		t.Fatalf("revoked token still trusted on disk: %s", raw)
	}
}

func TestClientSource(t *testing.T) {
	for _, c := range []struct {
		remote, fly, want string
	}{
		{"172.16.5.10:5555", "203.0.113.9", "203.0.113.9"},                // through Fly's proxy
		{"198.51.100.4:5555", "203.0.113.9", "198.51.100.4"},              // header from anyone else is ignored
		{"172.16.5.10:5555", "", "172.16.5.10"},                           // proxy without a header
		{"172.16.5.10:5555", "2001:db8:1:2:3:4:5:6", "2001:db8:1:2::/64"}, // IPv6 by /64
		{"[2001:db8:9::1]:5555", "", "2001:db8:9::/64"},
		{"[::ffff:198.51.100.4]:5555", "", "198.51.100.4"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.fly != "" {
			r.Header.Set("Fly-Client-IP", c.fly)
		}
		if got := auth.ClientSource(r); got != c.want {
			t.Errorf("remote %s, Fly-Client-IP %q: got %q, want %q", c.remote, c.fly, got, c.want)
		}
	}
}
