// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backfill_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/backfill"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// TestBackfillRecoversCommentsMissedWhileDown drives the real GitHub client
// against a fake API: issue 1 and its comment are recovered, a comment on
// pull request 2 is skipped, and a second run changes nothing.
func TestBackfillRecoversCommentsMissedWhileDown(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repositories/55/issues", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"node_id": "I_1", "number": 1, "title": "broken", "state": "open",
				"html_url": "https://github.com/acme/widget/issues/1", "updated_at": "2026-07-11T00:05:00Z",
				"user": map[string]any{"login": "alice"}},
			{"node_id": "PR_2", "number": 2, "title": "fix", "state": "open",
				"updated_at": "2026-07-11T00:06:00Z", "pull_request": map[string]any{}},
		})
	})
	mux.HandleFunc("/repositories/55/issues/comments", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 11, "node_id": "IC_on_issue", "body": "posted while down",
				"html_url":   "https://github.com/acme/widget/issues/1#issuecomment-11",
				"issue_url":  "https://api.github.com/repos/acme/widget/issues/1",
				"created_at": "2026-07-11T00:05:00Z", "updated_at": "2026-07-11T00:05:00Z",
				"user": map[string]any{"login": "bob"}},
			{"id": 12, "node_id": "IC_on_pr", "body": "lgtm",
				"issue_url":  "https://api.github.com/repos/acme/widget/issues/2",
				"created_at": "2026-07-11T00:06:00Z", "updated_at": "2026-07-11T00:06:00Z",
				"user": map[string]any{"login": "carol"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	r := &backfill.Runner{Catalog: cat, Lister: &backfill.GitHubAppClient{
		BaseURL: srv.URL, HTTP: srv.Client(),
		Token: func(context.Context, int64) (string, error) { return "tok", nil },
	}}
	if err := r.RunRepo(context.Background(), 55); err != nil {
		t.Fatal(err)
	}
	repo, err := cat.Get(55)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := repo.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(exp.Issues) != 1 || len(exp.Issues[0].Comments) != 1 {
		t.Fatalf("export %+v", exp)
	}
	c := exp.Issues[0].Comments[0]
	if c.CommentNodeID != "IC_on_issue" || c.IssueNodeID != "I_1" || c.CommentID != 11 ||
		c.Body != "posted while down" || c.AuthorLogin != "bob" || c.Rev != exp.Revision || exp.Issues[0].Rev != exp.Revision {
		t.Fatalf("recovered comment %+v (revision %d, issue rev %d)", c, exp.Revision, exp.Issues[0].Rev)
	}
	before := exp.Revision
	if err := r.RunRepo(context.Background(), 55); err != nil {
		t.Fatal(err)
	}
	if after, err := repo.Revision(); err != nil || after != before {
		t.Fatalf("second backfill moved revision %d -> %d (err %v)", before, after, err)
	}
}
