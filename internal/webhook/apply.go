// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"errors"
	"fmt"

	"github.com/marcelocantos/issuepipe/internal/store"
)

// ErrBadPayload wraps a delivery body that cannot be parsed.
var ErrBadPayload = errors.New("bad payload")

// Result says what Apply did with a delivery.
type Result struct {
	// Handled is false for events and payloads issuepipe does not store
	// (other event types, pull request comments, payloads without ids).
	Handled bool
	// Changed is true when exported content changed.
	Changed bool
}

// Apply stores an issues or issue_comment delivery in cat under the write
// rules in package store. now stamps tombstones (RFC 3339). A missing event
// name is read as an issues event, as GitHub's issues hooks always were.
// The webhook handler and the relay listener both call it, so both paths
// apply identical rules.
func Apply(cat *store.Catalog, event string, body []byte, now string) (Result, error) {
	switch event {
	case "issues", "":
		d, err := ParseIssuesDelivery(body)
		if err != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrBadPayload, err)
		}
		if d == nil {
			return Result{}, nil
		}
		repo, err := cat.Get(d.Issue.RepoID)
		if err != nil {
			return Result{}, err
		}
		var changed bool
		switch d.Action {
		case "deleted", "transferred":
			// The destination repository's own "opened" delivery creates
			// the transferred issue's new row.
			changed, err = repo.TombstoneIssue(d.Issue, now)
		default:
			changed, err = repo.ApplyIssue(d.Issue)
		}
		if err != nil {
			return Result{}, fmt.Errorf("store issue %s: %w", d.Issue.IssueNodeID, err)
		}
		return Result{Handled: true, Changed: changed}, nil
	case "issue_comment":
		d, err := ParseCommentDelivery(body)
		if err != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrBadPayload, err)
		}
		if d == nil {
			return Result{}, nil
		}
		repo, err := cat.Get(d.Issue.RepoID)
		if err != nil {
			return Result{}, err
		}
		var changed bool
		if d.Action == "deleted" {
			changed, err = repo.TombstoneComment(d.Issue, d.Comment, now)
		} else {
			changed, err = repo.ApplyComment(d.Issue, d.Comment)
		}
		if err != nil {
			return Result{}, fmt.Errorf("store comment %s: %w", d.Comment.CommentNodeID, err)
		}
		return Result{Handled: true, Changed: changed}, nil
	}
	return Result{}, nil
}
