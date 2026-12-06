// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

// Issue is one GitHub issue row keyed by stable node ids.
type Issue struct {
	IssueNodeID string
	RepoID      int64
	RepoNodeID  string
	Number      int64
	Title       string
	Body        string
	State       string
	LabelsJSON  string
	AuthorLogin string
	// AuthorAssociation is GitHub's relation of the author to the
	// repository (OWNER, COLLABORATOR, NONE, ...).
	AuthorAssociation string
	HTMLURL           string
	UpdatedAt         string
	RawJSON           string
	// Rev and DeletedAt are maintained by the store; callers leave them
	// zero when writing.
	Rev       int64
	DeletedAt string
}

// Comment is one GitHub issue comment, keyed by its node id and linked to
// its issue by the issue's node id.
type Comment struct {
	CommentNodeID string
	// CommentID is GitHub's numeric id, used in #issuecomment-<id> anchors.
	CommentID         int64
	IssueNodeID       string
	RepoID            int64
	AuthorLogin       string
	AuthorAssociation string
	Body              string
	HTMLURL           string
	CreatedAt         string
	UpdatedAt         string
	RawJSON           string
	// Rev and DeletedAt are maintained by the store.
	Rev       int64
	DeletedAt string
}
