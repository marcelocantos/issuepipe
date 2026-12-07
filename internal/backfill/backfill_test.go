// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backfill_test

import (
	"context"
	"errors"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/store"
)

type fakeLister struct {
	byRepo map[int64][]store.Issue
}

func (f *fakeLister) ListIssues(_ context.Context, repoID int64) ([]store.Issue, error) {
	return f.byRepo[repoID], nil
}

func TestColdStartBackfillReconstructs(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Seed an empty on-disk repo DB (volume "exists" after restart).
	if _, err := cat.Get(555); err != nil {
		t.Fatal(err)
	}
	_ = cat.Close()

	cat2, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat2.Close()

	lister := &fakeLister{byRepo: map[int64][]store.Issue{
		555: {{
			IssueNodeID: "I_bf1",
			RepoID:      555,
			RepoNodeID:  "R_555",
			Number:      3,
			Title:       "from backfill",
			State:       "open",
			LabelsJSON:  "[]",
			UpdatedAt:   "2026-07-01T00:00:00Z",
			RawJSON:     "{}",
		}},
	}}
	runner := &backfill.Runner{Catalog: cat2, Lister: lister}
	if err := runner.RunForDiscovered(context.Background()); err != nil {
		t.Fatal(err)
	}
	repo, err := cat2.Get(555)
	if err != nil {
		t.Fatal(err)
	}
	n, err := repo.CountIssues()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
	issue, ok, err := repo.GetIssue("I_bf1")
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if issue.Title != "from backfill" {
		t.Fatalf("title = %q", issue.Title)
	}
}

// errFirstLister fails the first ListIssues call and returns one issue after that.
type errFirstLister struct {
	calls int
}

func (f *errFirstLister) ListIssues(context.Context, int64) ([]store.Issue, error) {
	f.calls++
	if f.calls == 1 {
		return nil, errors.New("list failed")
	}
	return []store.Issue{{
		IssueNodeID: "I_later",
		Title:       "kept",
		State:       "open",
		LabelsJSON:  "[]",
		UpdatedAt:   "t",
		RawJSON:     "{}",
	}}, nil
}

func TestRunForDiscoveredContinuesAfterListError(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	for _, id := range []int64{10, 20} {
		if _, err := cat.Get(id); err != nil {
			t.Fatal(err)
		}
	}
	lister := &errFirstLister{}
	runner := &backfill.Runner{Catalog: cat, Lister: lister}
	err = runner.RunForDiscovered(context.Background())
	if err == nil {
		t.Fatal("expected the list error to be returned")
	}
	if lister.calls != 2 {
		t.Fatalf("ListIssues calls = %d, want 2 (first error skipped the later repo)", lister.calls)
	}
	var found int
	for _, id := range []int64{10, 20} {
		repo, err := cat.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		issue, ok, err := repo.GetIssue("I_later")
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			found++
			if issue.Title != "kept" {
				t.Fatalf("title = %q", issue.Title)
			}
		}
	}
	if found != 1 {
		t.Fatalf("later repo upserts = %d, want 1", found)
	}
}

// Backfill runs while the listener already accepts webhooks. An issue the
// lister read before a webhook updated it must not replace the newer row.
func TestBackfillDoesNotOverwriteNewerRow(t *testing.T) {
	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	repo, err := cat.Get(555)
	if err != nil {
		t.Fatal(err)
	}
	fromWebhook := store.Issue{
		IssueNodeID: "I_1",
		RepoID:      555,
		RepoNodeID:  "R_1",
		Number:      1,
		Title:       "closed by webhook",
		State:       "closed",
		LabelsJSON:  "[]",
		UpdatedAt:   "2026-07-12T00:00:00Z",
		RawJSON:     "{}",
	}
	if err := repo.UpsertIssue(fromWebhook); err != nil {
		t.Fatal(err)
	}
	listed := fromWebhook
	listed.Title = "listed before the webhook"
	listed.State = "open"
	listed.UpdatedAt = "2026-07-11T00:00:00Z"
	runner := &backfill.Runner{
		Catalog: cat,
		Lister:  &fakeLister{byRepo: map[int64][]store.Issue{555: {listed}}},
	}
	if err := runner.RunForDiscovered(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, ok, err := repo.GetIssue("I_1")
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got != fromWebhook {
		t.Fatalf("backfill replaced a newer row\n got: %+v\nwant: %+v", got, fromWebhook)
	}
}
