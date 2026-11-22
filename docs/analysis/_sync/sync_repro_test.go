// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package syncrepro reproduces the sync defects reported in
// docs/analysis/sync-2026-11-22.md. Every test asserts the DESIRED
// behaviour, so on the analysed tree (06f8a59) each one fails; a failure is
// the reproduction. The directory name starts with "_" so `go test ./...`
// skips it; run it explicitly:
//
//	go test -count=1 -v ./docs/analysis/_sync/
//
// All remote services are fakes: GitHub's webhook sender is a direct call to
// webhook.Handler, GitHub's REST API is an httptest.Server on a random port.
package syncrepro

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/webhook"
)

const secret = "test-secret"

// event builds an issues webhook payload in GitHub's shape.
func event(action, nodeID string, number int64, title, state, updatedAt string, repoID int64, extra string) []byte {
	return []byte(fmt.Sprintf(`{
  "action": %q,
  "issue": {"node_id": %q, "number": %d, "title": %q, "body": "b", "state": %q,
            "html_url": "https://github.com/acme/w/issues/%d", "updated_at": %q,
            "user": {"login": "alice"}, "labels": []},
  "repository": {"id": %d, "node_id": "R_%d"}%s
}`, action, nodeID, number, title, state, number, updatedAt, repoID, repoID, extra))
}

func deliver(t *testing.T, h http.Handler, body []byte) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook/github", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", webhook.SignBody(secret, body))
	req.Header.Set("X-GitHub-Event", "issues")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Code
}

func openCatalog(t *testing.T) (*store.Catalog, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat, dir
}

func mustIssue(t *testing.T, cat *store.Catalog, repoID int64, nodeID string) (store.Issue, bool) {
	t.Helper()
	repo, err := cat.Get(repoID)
	if err != nil {
		t.Fatal(err)
	}
	is, ok, err := repo.GetIssue(nodeID)
	if err != nil {
		t.Fatal(err)
	}
	return is, ok
}

// D1 / I2: an older delivery must not overwrite a newer one. GitHub does not
// guarantee delivery order, handlers run concurrently, and "Redeliver" in the
// GitHub UI replays an old payload verbatim.
func TestOlderDeliveryDoesNotOverwriteNewer(t *testing.T) {
	cat, _ := openCatalog(t)
	h := &webhook.Handler{Secret: secret, Catalog: cat}

	newer := event("closed", "I_1", 1, "final title", "closed", "2026-11-22T10:00:05Z", 10, "")
	older := event("opened", "I_1", 1, "first title", "open", "2026-11-22T10:00:00Z", 10, "")

	if c := deliver(t, h, newer); c != 200 {
		t.Fatalf("newer: %d", c)
	}
	if c := deliver(t, h, older); c != 200 { // arrives late / redelivered
		t.Fatalf("older: %d", c)
	}
	got, _ := mustIssue(t, cat, 10, "I_1")
	if got.State != "closed" || got.Title != "final title" {
		t.Errorf("lost update: row is %q/%q (updated_at %s), want closed/\"final title\" (2026-11-22T10:00:05Z)",
			got.State, got.Title, got.UpdatedAt)
	}
}

// D2 / I3: a deleted issue must leave the table (or be marked deleted).
func TestDeletedIssueIsRemoved(t *testing.T) {
	cat, _ := openCatalog(t)
	h := &webhook.Handler{Secret: secret, Catalog: cat}

	deliver(t, h, event("opened", "I_2", 2, "spam", "open", "2026-11-22T10:00:00Z", 10, ""))
	if c := deliver(t, h, event("deleted", "I_2", 2, "spam", "open", "2026-11-22T10:01:00Z", 10, "")); c != 200 {
		t.Fatalf("deleted: %d", c)
	}
	if got, ok := mustIssue(t, cat, 10, "I_2"); ok {
		t.Errorf("deleted issue still exported as a live row: state=%q raw action=deleted", got.State)
	}
}

// D3 / I4: a transferred issue must leave the source repository's table.
func TestTransferredIssueLeavesSourceRepo(t *testing.T) {
	cat, _ := openCatalog(t)
	h := &webhook.Handler{Secret: secret, Catalog: cat}

	deliver(t, h, event("opened", "I_3", 3, "move me", "open", "2026-11-22T10:00:00Z", 10, ""))
	// GitHub sends "transferred" to the source repo; the issue object is the
	// OLD issue (still state open), the new one is under changes.new_issue.
	extra := `, "changes": {"new_issue": {"node_id": "I_3new", "number": 1},
	            "new_repository": {"id": 20, "node_id": "R_20"}}`
	deliver(t, h, event("transferred", "I_3", 3, "move me", "open", "2026-11-22T10:02:00Z", 10, extra))
	// Destination repo receives an "opened" for the new node id.
	deliver(t, h, event("opened", "I_3new", 1, "move me", "open", "2026-11-22T10:02:00Z", 20, ""))

	if got, ok := mustIssue(t, cat, 10, "I_3"); ok {
		t.Errorf("transferred issue still a live row in the source repo: state=%q; it now exists in two tables", got.State)
	}
}

// fakeGitHubIssues serves GET /repositories/{id}/issues from a map; repos
// not in the map answer 404 (deleted repo or revoked access).
func fakeGitHubIssues(t *testing.T, byRepo map[int64][]map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id int64
		if _, err := fmt.Sscanf(r.URL.Path, "/repositories/%d/issues", &id); err != nil {
			http.NotFound(w, r)
			return
		}
		issues, ok := byRepo[id]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("page") != "1" {
			issues = nil
		}
		if issues == nil {
			issues = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(issues)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ghIssue(nodeID string, number int64, title, state, updatedAt string) map[string]any {
	return map[string]any{
		"node_id": nodeID, "number": number, "title": title, "body": "b",
		"state": state, "html_url": "u", "updated_at": updatedAt,
		"user": map[string]any{"login": "alice"}, "labels": []any{},
	}
}

func runner(cat *store.Catalog, srv *httptest.Server) *backfill.Runner {
	return &backfill.Runner{
		Catalog: cat,
		Lister: &backfill.GitHubAppClient{
			BaseURL: srv.URL,
			HTTP:    srv.Client(),
			Token:   func(context.Context, int64) (string, error) { return "tok", nil },
		},
	}
}

// D4 / I6: backfill must not blank a field the webhook stored.
func TestBackfillKeepsRepoNodeID(t *testing.T) {
	cat, _ := openCatalog(t)
	h := &webhook.Handler{Secret: secret, Catalog: cat}
	deliver(t, h, event("opened", "I_4", 4, "t", "open", "2026-11-22T10:00:00Z", 10, ""))

	srv := fakeGitHubIssues(t, map[int64][]map[string]any{
		10: {ghIssue("I_4", 4, "t", "open", "2026-11-22T10:00:00Z")},
	})
	if err := runner(cat, srv).RunForDiscovered(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := mustIssue(t, cat, 10, "I_4")
	if got.RepoNodeID != "R_10" {
		t.Errorf("backfill blanked repo_node_id: got %q, want R_10", got.RepoNodeID)
	}
}

// D5 / I5: one repository that GitHub no longer serves (deleted, renamed
// away from the token, access revoked) must not stop the boot backfill of
// every other repository.
func TestBackfillContinuesPastFailingRepo(t *testing.T) {
	cat, _ := openCatalog(t)
	// Two Masters on disk: repo 1 (now 404 on GitHub) sorts before repo 2.
	for _, id := range []int64{1, 2} {
		if _, err := cat.Get(id); err != nil {
			t.Fatal(err)
		}
	}
	srv := fakeGitHubIssues(t, map[int64][]map[string]any{
		2: {ghIssue("I_missed", 7, "created while we were down", "open", "2026-11-22T11:00:00Z")},
	})
	err := runner(cat, srv).RunForDiscovered(context.Background())
	t.Logf("RunForDiscovered error (main.go logs it as non-fatal): %v", err)
	if _, ok := mustIssue(t, cat, 2, "I_missed"); !ok {
		t.Errorf("repo 2 was never backfilled because repo 1 answered 404; this repeats on every boot")
	}
}

// D6 / I3: backfill is the reconcile path, so it must remove rows GitHub no
// longer lists (deleted issues, issues transferred away).
func TestBackfillRemovesIssuesGitHubNoLongerLists(t *testing.T) {
	cat, _ := openCatalog(t)
	h := &webhook.Handler{Secret: secret, Catalog: cat}
	deliver(t, h, event("opened", "I_gone", 5, "t", "open", "2026-11-22T10:00:00Z", 10, ""))
	// The "deleted" delivery failed (process down); GitHub now lists nothing.
	srv := fakeGitHubIssues(t, map[int64][]map[string]any{10: {}})
	if err := runner(cat, srv).RunForDiscovered(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := mustIssue(t, cat, 10, "I_gone"); ok {
		t.Errorf("issue absent from GitHub's full listing survives reconcile")
	}
}

// D7 / I8: reading the export must not create a Master; a created Master is
// then listed by /v1/repos and backfilled on every boot.
func TestExportReadDoesNotCreateMaster(t *testing.T) {
	cat, dir := openCatalog(t)
	if _, err := cat.Get(100); err != nil { // the only real Master
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}, {"id": 777}})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	h := &api.Handler{Catalog: cat, GitHub: &auth.GitHub{BaseURL: gh.URL, HTTP: gh.Client()}}

	req := httptest.NewRequest(http.MethodGet, "/v1/repos/777/issues", nil)
	req.Header.Set("Authorization", "Bearer alice")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	t.Logf("GET /v1/repos/777/issues -> %d %s", rr.Code, strings.TrimSpace(rr.Body.String()))

	if _, err := os.Stat(filepath.Join(dir, "repo_777.db")); err == nil {
		t.Errorf("a read created repo_777.db; DiscoverRepoIDs now returns it to /v1/repos and to boot backfill")
	}
}

// D8 / I7: concurrent deliveries to one repository must all be applied and
// must not use the non-thread-safe sqlpipe handle from two goroutines. Run
// with -race to see the Go-side report; the C side is unchecked by -race.
func TestConcurrentDeliveriesOneRepo(t *testing.T) { concurrentDeliveries(t, 8, 50) }

// Smallest load: two deliveries in flight at once, the normal case when an
// issue is labelled and assigned in one action.
func TestTwoConcurrentDeliveriesOneRepo(t *testing.T) { concurrentDeliveries(t, 2, 100) }

func concurrentDeliveries(t *testing.T, workers, each int) {
	cat, _ := openCatalog(t)
	h := &webhook.Handler{Secret: secret, Catalog: cat}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []int
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				n := int64(w*each + i + 1)
				c := deliver(t, h, event("opened", fmt.Sprintf("I_c%d", n), n, "t", "open", "2026-11-22T10:00:00Z", 10, ""))
				if c != 200 {
					mu.Lock()
					bad = append(bad, c)
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	repo, _ := cat.Get(10)
	n, err := repo.CountIssues()
	if err != nil {
		t.Fatal(err)
	}
	seq := repo.Master.CurrentSeq()
	t.Logf("rows=%d master seq=%d non-200=%d %v", n, seq, len(bad), firstN(bad, 5))
	if len(bad) > 0 || n != int64(workers*each) {
		t.Errorf("concurrent deliveries: %d rows of %d, %d deliveries answered non-200 (GitHub will not retry them)",
			n, workers*each, len(bad))
	}
}

func firstN(xs []int, n int) []int {
	if len(xs) < n {
		return xs
	}
	return xs[:n]
}
