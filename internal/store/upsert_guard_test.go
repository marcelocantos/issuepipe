// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/store"
)

func openRepo(t *testing.T, id int64) (*store.Catalog, *store.RepoDB) {
	t.Helper()
	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	repo, err := cat.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return cat, repo
}

// A stale copy of an issue must not roll the row back. Two paths deliver
// stale copies: cold-start backfill, which lists while webhooks are
// already being served, and a replayed signed webhook delivery.
func TestUpsertIgnoresOlderUpdate(t *testing.T) {
	_, repo := openRepo(t, 7)
	closed := store.Issue{
		IssueNodeID: "I_1",
		RepoID:      7,
		RepoNodeID:  "R_7",
		Number:      1,
		Title:       "closed later",
		State:       "closed",
		LabelsJSON:  "[]",
		UpdatedAt:   "2026-07-12T00:00:00Z",
		RawJSON:     `{"v":2}`,
	}
	if err := repo.UpsertIssue(closed); err != nil {
		t.Fatal(err)
	}
	stale := closed
	stale.Title = "open earlier"
	stale.State = "open"
	stale.UpdatedAt = "2026-07-11T00:00:00Z"
	stale.RawJSON = `{"v":1}`
	if err := repo.UpsertIssue(stale); err != nil {
		t.Fatal(err)
	}
	got, ok, err := repo.GetIssue("I_1")
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got != closed {
		t.Fatalf("an older update replaced the row\n got: %+v\nwant: %+v", got, closed)
	}

	newer := closed
	newer.Title = "reopened"
	newer.State = "open"
	newer.UpdatedAt = "2026-07-13T00:00:00Z"
	if err := repo.UpsertIssue(newer); err != nil {
		t.Fatal(err)
	}
	got, _, err = repo.GetIssue("I_1")
	if err != nil {
		t.Fatal(err)
	}
	if got != newer {
		t.Fatalf("a newer update was not applied\n got: %+v\nwant: %+v", got, newer)
	}
}

// The listener now serves webhooks while backfill writes the same repo.
// Each upsert is a write followed by a Master flush, and every upsert
// must produce its own changeset.
func TestUpsertConcurrentWritersEachFlush(t *testing.T) {
	_, repo := openRepo(t, 7)
	const writers, perWriter = 8, 100
	before := repo.Master.CurrentSeq()
	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				errs <- repo.UpsertIssue(store.Issue{
					IssueNodeID: fmt.Sprintf("I_%d_%d", w, i),
					RepoID:      7,
					RepoNodeID:  "R_7",
					Number:      int64(w*perWriter + i),
					State:       "open",
					LabelsJSON:  "[]",
					UpdatedAt:   "2026-07-11T00:00:00Z",
					RawJSON:     "{}",
				})
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	n, err := repo.CountIssues()
	if err != nil {
		t.Fatal(err)
	}
	if n != writers*perWriter {
		t.Fatalf("rows = %d, want %d", n, writers*perWriter)
	}
	if got := int(repo.Master.CurrentSeq() - before); got != writers*perWriter {
		t.Fatalf("changesets = %d, want %d (one per upsert)", got, writers*perWriter)
	}
}

// Backfill runs in the background, so shutdown can close the catalog
// while it still holds a RepoDB.
func TestUpsertAfterCloseReturnsError(t *testing.T) {
	cat, repo := openRepo(t, 7)
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	err := repo.UpsertIssue(store.Issue{IssueNodeID: "I_1", RepoID: 7, LabelsJSON: "[]"})
	if err == nil {
		t.Fatal("upsert on a closed repo reported success")
	}
}
