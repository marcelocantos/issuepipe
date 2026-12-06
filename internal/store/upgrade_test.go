// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"path/filepath"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
)

// preV3IssuesDDL is the issues table as v0.2.0 shipped it, before rev,
// deleted_at, comments and repo_meta. Production volumes hold this shape.
const preV3IssuesDDL = `
CREATE TABLE issues (
  id INTEGER PRIMARY KEY,
  issue_node_id TEXT NOT NULL UNIQUE,
  repo_id INTEGER NOT NULL,
  repo_node_id TEXT NOT NULL,
  number INTEGER NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  body TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'open',
  labels_json TEXT NOT NULL DEFAULT '[]',
  author_login TEXT NOT NULL DEFAULT '',
  html_url TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL DEFAULT '',
  raw_json TEXT NOT NULL DEFAULT ''
);
INSERT INTO issues (issue_node_id, repo_id, repo_node_id, number, title, updated_at)
VALUES ('I_old', 5, 'R_5', 1, 'from v0.2.0', '2026-07-01T00:00:00Z');
`

func TestOpensPreV3Database(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlpipe.OpenDatabase(filepath.Join(dir, "repo_5.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(preV3IssuesDDL); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	repo, err := cat.Get(5)
	if err != nil {
		t.Fatalf("open pre-v3 database: %v", err)
	}
	exp, err := repo.Export()
	if err != nil {
		t.Fatal(err)
	}
	if exp.Revision != 0 || len(exp.Issues) != 1 || exp.Issues[0].Title != "from v0.2.0" ||
		exp.Issues[0].Rev != 0 || exp.Issues[0].DeletedAt != "" {
		t.Fatalf("upgraded export %+v", exp)
	}
	// The old row takes a comment and advances like a new one.
	changed, err := repo.ApplyComment(store.Issue{}, store.Comment{
		CommentNodeID: "IC_1", IssueNodeID: "I_old", RepoID: 5, Body: "hi",
		CreatedAt: "2026-07-02T00:00:00Z", UpdatedAt: "2026-07-02T00:00:00Z",
	})
	if err != nil || !changed {
		t.Fatalf("comment on upgraded row: changed=%v err=%v", changed, err)
	}
	exp, err = repo.Export()
	if err != nil {
		t.Fatal(err)
	}
	if exp.Revision != 1 || exp.Issues[0].Rev != 1 || len(exp.Issues[0].Comments) != 1 {
		t.Fatalf("after comment %+v", exp)
	}
}

func TestLookupDoesNotCreate(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	if _, err := cat.Lookup(777); err != store.ErrNoRepo {
		t.Fatalf("Lookup(777) err = %v, want ErrNoRepo", err)
	}
	if ids, err := cat.DiscoverRepoIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("repos on disk after Lookup = %v (err %v)", ids, err)
	}
	if _, err := cat.Get(777); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Lookup(777); err != nil {
		t.Fatalf("Lookup after Get: %v", err)
	}
}
