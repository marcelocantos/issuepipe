// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

// IssuesDDL creates the per-repo issues table when missing.
//
// sqlpipe Master requires an INTEGER PRIMARY KEY rowid alias on every
// replicated table. Business identity stays on issue_node_id (unique):
// stable GitHub node ids, never owner/name strings.
//
// We use CREATE TABLE IF NOT EXISTS (not sqlift open-time migrate) so
// reopening an existing Master DB does not try to "migrate away"
// sqlpipe's own _sqlpipe_meta tables.
const IssuesDDL = `
CREATE TABLE IF NOT EXISTS issues (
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
`

// columnsAdded are columns added after their table first shipped. CREATE TABLE IF NOT EXISTS leaves an existing table alone, so
// ensureSchema adds any that are missing before the Master starts.
//
//   - rev: the repository revision at which this issue or one of its
//     comments last changed (see repo_meta.revision).
//   - deleted_at: non-empty once the issue was deleted or transferred
//     away. The row stays as a tombstone so a late delivery cannot revive it.
//   - author_association (both tables, 0.5.0): GitHub's OWNER, MEMBER,
//     COLLABORATOR, CONTRIBUTOR, FIRST_TIME_CONTRIBUTOR, NONE, ..., so a
//     consumer can tell reports from outsiders apart.
var columnsAdded = []struct{ Table, Name, DDL string }{
	{"issues", "rev", `ALTER TABLE issues ADD COLUMN rev INTEGER NOT NULL DEFAULT 0`},
	{"issues", "deleted_at", `ALTER TABLE issues ADD COLUMN deleted_at TEXT NOT NULL DEFAULT ''`},
	{"issues", "author_association", `ALTER TABLE issues ADD COLUMN author_association TEXT NOT NULL DEFAULT ''`},
	{"comments", "author_association", `ALTER TABLE comments ADD COLUMN author_association TEXT NOT NULL DEFAULT ''`},
}

// CommentsDDL creates the per-repo issue comment table. Business identity
// is comment_node_id; issue_node_id links each comment to its issue.
// deleted_at is non-empty for a deleted comment, whose body is emptied.
const CommentsDDL = `
CREATE TABLE IF NOT EXISTS comments (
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
CREATE INDEX IF NOT EXISTS comments_issue ON comments(issue_node_id);
`

// MetaDDL holds the repository revision: a counter that rises by one each
// time stored issue or comment content changes. Exactly one row, id 1.
const MetaDDL = `
CREATE TABLE IF NOT EXISTS repo_meta (
  id INTEGER PRIMARY KEY,
  revision INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO repo_meta (id, revision) VALUES (1, 0);
`
