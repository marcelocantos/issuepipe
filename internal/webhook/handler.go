// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"io"
	"log"
	"net/http"
	"time"

	"github.com/marcelocantos/issuepipe/internal/store"
)

// Handler serves GitHub issues and issue_comment webhooks into a
// store.Catalog.
type Handler struct {
	Secret  string
	Catalog *store.Catalog
	// MaxBody is the max request body size (default 1 MiB).
	MaxBody int64
	// Now stamps tombstones; nil means time.Now.
	Now func() time.Time
}

// ServeHTTP implements http.Handler for POST /webhook/github.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	max := h.MaxBody
	if max <= 0 {
		max = 1 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > max {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	sig := r.Header.Get("X-Hub-Signature-256")
	if err := VerifySignature(h.Secret, body, sig); err != nil {
		log.Printf("webhook: reject signature: %v", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	event := r.Header.Get("X-GitHub-Event")
	var changed, handled bool
	switch event {
	case "ping":
		// Delivery check only.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"event":"ping"}`))
		return
	case "issues", "":
		// A missing event header has always been read as an issues event.
		d, err := ParseIssuesDelivery(body)
		if err != nil {
			log.Printf("webhook: parse issues: %v", err)
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		if d != nil {
			handled = true
			changed, err = h.applyIssues(d)
			if err != nil {
				log.Printf("webhook: store issue %s: %v", d.Issue.IssueNodeID, err)
				http.Error(w, "store error", http.StatusInternalServerError)
				return
			}
		}
	case "issue_comment":
		d, err := ParseCommentDelivery(body)
		if err != nil {
			log.Printf("webhook: parse issue_comment: %v", err)
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		if d != nil {
			handled = true
			changed, err = h.applyComment(d)
			if err != nil {
				log.Printf("webhook: store comment %s: %v", d.Comment.CommentNodeID, err)
				http.Error(w, "store error", http.StatusInternalServerError)
				return
			}
		}
	}
	if !handled {
		// Accept but ignore other events, pull request comments and payloads
		// without stable ids, so GitHub does not retry them.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"ignored":true}`))
		return
	}
	log.Printf("webhook: %s delivery %s changed=%v", event, r.Header.Get("X-GitHub-Delivery"), changed)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if changed {
		_, _ = w.Write([]byte(`{"ok":true,"changed":true}`))
	} else {
		_, _ = w.Write([]byte(`{"ok":true,"changed":false}`))
	}
}

// applyIssues stores an issues delivery. A deleted issue, or one
// transferred to another repository, becomes a tombstone in this one; the
// destination repository's own "opened" delivery creates its new row.
func (h *Handler) applyIssues(d *IssuesDelivery) (bool, error) {
	repo, err := h.Catalog.Get(d.Issue.RepoID)
	if err != nil {
		return false, err
	}
	switch d.Action {
	case "deleted", "transferred":
		return repo.TombstoneIssue(d.Issue, h.now())
	default:
		return repo.ApplyIssue(d.Issue)
	}
}

// applyComment stores an issue_comment delivery.
func (h *Handler) applyComment(d *CommentDelivery) (bool, error) {
	repo, err := h.Catalog.Get(d.Issue.RepoID)
	if err != nil {
		return false, err
	}
	if d.Action == "deleted" {
		return repo.TombstoneComment(d.Issue, d.Comment, h.now())
	}
	return repo.ApplyComment(d.Issue, d.Comment)
}

func (h *Handler) now() string {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	return now().UTC().Format(time.RFC3339)
}
