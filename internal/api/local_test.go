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
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/readlimit"
	"github.com/marcelocantos/issuepipe/internal/store"
)

const (
	localToken = "local-secret"
	cvRepo     = 1162403821
)

func localHandler(t *testing.T, maxWait time.Duration) (*api.Handler, *store.Catalog) {
	t.Helper()
	cat, err := store.OpenCatalog(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return &api.Handler{
		Catalog: cat,
		Local:   &api.LocalAuth{Token: localToken, Repos: api.FixedRepos(cvRepo)},
		MaxWait: maxWait,
	}, cat
}

func call(h http.Handler, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func revisionOf(t *testing.T, rr *httptest.ResponseRecorder) int64 {
	t.Helper()
	var body struct {
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, rr.Body.String())
	}
	return body.Revision
}

func TestLocalAuthAndConfiguredRepos(t *testing.T) {
	h, cat := localHandler(t, time.Second)
	if rr := call(h, "/v1/repos", "wrong"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rr.Code)
	}
	if rr := call(h, "/v1/repos", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rr.Code)
	}
	rr := call(h, "/v1/repos", localToken)
	if rr.Code != http.StatusOK || rr.Body.String() != `{"repos":[1162403821]}`+"\n" {
		t.Fatalf("repos: %d %s", rr.Code, rr.Body.String())
	}
	// Configured before any delivery: an empty export, and nothing created.
	rr = call(h, "/v1/repos/1162403821/issues", localToken)
	if rr.Code != http.StatusOK || revisionOf(t, rr) != 0 {
		t.Fatalf("configured repo: %d %s", rr.Code, rr.Body.String())
	}
	if ids, err := cat.DiscoverRepoIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("export created %v (err %v)", ids, err)
	}
	// A repository with data that is not configured stays forbidden.
	repo, err := cat.Get(55)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertIssue(store.Issue{IssueNodeID: "I_55", RepoID: 55, UpdatedAt: "t"}); err != nil {
		t.Fatal(err)
	}
	if rr := call(h, "/v1/repos/55/issues", localToken); rr.Code != http.StatusForbidden {
		t.Fatalf("unconfigured repo: %d", rr.Code)
	}
}

func TestWaitAfterWakesOnFirstDelivery(t *testing.T) {
	h, cat := localHandler(t, 10*time.Second)
	type result struct {
		rr      *httptest.ResponseRecorder
		elapsed time.Duration
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		rr := call(h, "/v1/repos/1162403821/issues?wait_after=0", localToken)
		done <- result{rr, time.Since(start)}
	}()
	select {
	case r := <-done:
		t.Fatalf("returned before any change: %s", r.rr.Body.String())
	case <-time.After(200 * time.Millisecond):
	}
	// The repository's first delivery creates its database and wakes the
	// waiter.
	repo, err := cat.Get(cvRepo)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertIssue(store.Issue{IssueNodeID: "I_1", RepoID: cvRepo, Number: 1, Title: "pilot", UpdatedAt: "t"}); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.rr.Code != http.StatusOK || revisionOf(t, r.rr) != 1 || r.elapsed > 5*time.Second {
		t.Fatalf("woke after %v: %d %s", r.elapsed, r.rr.Code, r.rr.Body.String())
	}
	// Already past the revision: answers at once.
	start = time.Now()
	if rr := call(h, "/v1/repos/1162403821/issues?wait_after=0", localToken); revisionOf(t, rr) != 1 || time.Since(start) > time.Second {
		t.Fatalf("stale wait_after blocked for %v", time.Since(start))
	}
	if rr := call(h, "/v1/repos/1162403821/issues?wait_after=-1", localToken); rr.Code != http.StatusBadRequest {
		t.Fatalf("negative wait_after: %d", rr.Code)
	}
}

func TestWaitAfterTimesOutWithTheNormalExport(t *testing.T) {
	h, _ := localHandler(t, 300*time.Millisecond)
	start := time.Now()
	rr := call(h, "/v1/repos/1162403821/issues?wait_after=0", localToken)
	elapsed := time.Since(start)
	if rr.Code != http.StatusOK || revisionOf(t, rr) != 0 || elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("timeout after %v: %d %s", elapsed, rr.Code, rr.Body.String())
	}
}

// wait_after holds the request open past the server's read deadline; it must
// still answer rather than be cancelled by it, and the next long poll on the
// same keep-alive connection must wait too (a deadline left on the
// connection cancels its context, so later requests would return at once).
func TestWaitAfterSurvivesTheServerReadDeadline(t *testing.T) {
	h, _ := localHandler(t, 1500*time.Millisecond)
	srv := httptest.NewServer(readlimit.Wrap(h, 400*time.Millisecond))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}}
	defer client.CloseIdleConnections()
	for i := 0; i < 2; i++ {
		var reused bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(c httptrace.GotConnInfo) { reused = c.Reused },
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/repos/"+itoa(cvRepo)+"/issues?wait_after=5", nil)
		req.Header.Set("Authorization", "Bearer "+localToken)
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("long poll %d broken by the read deadline: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("long poll %d: status %d", i+1, resp.StatusCode)
		}
		if since := time.Since(start); since < 1200*time.Millisecond {
			t.Fatalf("long poll %d (reused conn %v) answered after %v, before the wait", i+1, reused, since)
		}
		if i == 1 && !reused {
			t.Fatal("second long poll did not reuse the connection; the test proves nothing")
		}
	}
}
