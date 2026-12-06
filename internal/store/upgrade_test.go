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

// A write that fails inside its transaction must leave the handle usable:
// the next write for the repository succeeds.
func TestFailedWriteRollsBack(t *testing.T) {
	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	repo, err := cat.Get(9)
	if err != nil {
		t.Fatal(err)
	}
	// The delivered issue does not match the comment's issue: refused
	// after BEGIN.
	if _, err := repo.ApplyComment(store.Issue{IssueNodeID: "I_a", RepoID: 9, UpdatedAt: "t"},
		store.Comment{CommentNodeID: "IC_1", IssueNodeID: "I_b", RepoID: 9}); err == nil {
		t.Fatal("mismatched issue accepted")
	}
	if rev, err := repo.Revision(); err != nil || rev != 0 {
		t.Fatalf("revision after failed write = %d (err %v), want 0", rev, err)
	}
	if changed, err := repo.ApplyIssue(store.Issue{IssueNodeID: "I_a", RepoID: 9, UpdatedAt: "t"}); err != nil || !changed {
		t.Fatalf("write after failed write: changed=%v err=%v", changed, err)
	}
}

func TestUseAfterCloseIsAnError(t *testing.T) {
	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := cat.Get(9)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ApplyIssue(store.Issue{IssueNodeID: "I_a", RepoID: 9}); err != store.ErrClosed {
		t.Fatalf("write after close: %v, want ErrClosed", err)
	}
	if _, err := repo.Export(); err != store.ErrClosed {
		t.Fatalf("export after close: %v, want ErrClosed", err)
	}
}

func TestClosedCatalogOpensNothing(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Get(3); err != store.ErrClosed {
		t.Fatalf("Get after Close: %v, want ErrClosed", err)
	}
	if ids, err := cat.DiscoverRepoIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("files after Get on closed catalog: %v (err %v)", ids, err)
	}
}

// v04CommentsDDL is the comments table as 0.3.0 and 0.4.0 shipped it,
// before author_association.
const v04CommentsDDL = `
CREATE TABLE comments (
  id INTEGER PRIMARY KEY,
  comment_node_id TEXT NOT NULL UNIQUE,
  comment_id INTEGER NOT NULL DEFAULT 0,
  issue_node_id TEXT NOT NULL,
  repo_id INTEGER NOT NULL,
  author_login TEXT NOT NULL DEFAULT '',
  body TEXT NOT NULL DEFAULT '',
  html_url TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL DEFAULT '',
  deleted_at TEXT NOT NULL DEFAULT '',
  rev INTEGER NOT NULL DEFAULT 0,
  raw_json TEXT NOT NULL DEFAULT ''
);
INSERT INTO comments (comment_node_id, issue_node_id, repo_id, body, created_at, updated_at)
VALUES ('IC_old', 'I_old', 5, 'from 0.4', '2026-07-01T00:00:00Z', '2026-07-01T00:00:00Z');
`

func TestOpensV04CommentsTable(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlpipe.OpenDatabase(filepath.Join(dir, "repo_5.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(preV3IssuesDDL + v04CommentsDDL); err != nil {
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
		t.Fatalf("open 0.4 database: %v", err)
	}
	c, ok, err := repo.GetComment("IC_old")
	if err != nil || !ok || c.Body != "from 0.4" || c.AuthorAssociation != "" {
		t.Fatalf("old comment %+v ok=%v err=%v", c, ok, err)
	}
	// The same comment redelivered with its association records it.
	changed, err := repo.ApplyComment(store.Issue{}, store.Comment{CommentNodeID: "IC_old", IssueNodeID: "I_old", RepoID: 5,
		Body: "from 0.4", AuthorAssociation: "NONE", CreatedAt: "2026-07-01T00:00:00Z", UpdatedAt: "2026-07-01T00:00:00Z"})
	if err != nil || !changed {
		t.Fatalf("association update: changed=%v err=%v", changed, err)
	}
	if c, _, _ := repo.GetComment("IC_old"); c.AuthorAssociation != "NONE" {
		t.Fatalf("association %q", c.AuthorAssociation)
	}
}
