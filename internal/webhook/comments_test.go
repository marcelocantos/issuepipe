// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/webhook"
)

const (
	testSecret   = "sekrit"
	testRepoID   = 99112233
	testIssueID  = "I_kwDOABCD123"
	testComment  = "IC_kwDOABCD456"
	issueEvent   = "issues"
	commentEvent = "issue_comment"
)

// issuePayload builds an issues event for the test issue.
func issuePayload(action, title, body, updatedAt string) []byte {
	return mustJSON(map[string]any{
		"action": action,
		"issue": map[string]any{
			"node_id": testIssueID, "number": 42, "title": title, "body": body,
			"state": "open", "html_url": "https://github.com/acme/widget/issues/42",
			"updated_at": updatedAt, "user": map[string]any{"login": "alice"}, "author_association": "OWNER",
			"labels": []map[string]any{{"name": "bug"}},
		},
		"repository": map[string]any{"id": testRepoID, "node_id": "R_kgDOABCDxyz"},
	})
}

// commentPayload builds an issue_comment event on the test issue.
func commentPayload(action, commentNodeID, body, commentUpdatedAt string, onPR bool) []byte {
	issue := map[string]any{
		"node_id": testIssueID, "number": 42, "title": "Fix the thing", "body": "details",
		"state": "open", "html_url": "https://github.com/acme/widget/issues/42",
		"updated_at": commentUpdatedAt, "user": map[string]any{"login": "alice"}, "author_association": "OWNER",
		"labels": []map[string]any{{"name": "bug"}},
	}
	if onPR {
		issue["pull_request"] = map[string]any{"url": "https://api.github.com/repos/acme/widget/pulls/42"}
	}
	return mustJSON(map[string]any{
		"action": action,
		"issue":  issue,
		"comment": map[string]any{
			"id": 456, "node_id": commentNodeID, "body": body,
			"html_url":   "https://github.com/acme/widget/issues/42#issuecomment-456",
			"created_at": "2026-07-11T00:00:10Z", "updated_at": commentUpdatedAt,
			"user": map[string]any{"login": "bob"}, "author_association": "FIRST_TIME_CONTRIBUTOR",
		},
		"repository": map[string]any{"id": testRepoID, "node_id": "R_kgDOABCDxyz"},
	})
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// deliver posts a signed delivery and returns the decoded JSON reply.
func deliver(t *testing.T, h http.Handler, event string, body []byte) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook/github", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", webhook.SignBody(testSecret, body))
	req.Header.Set("X-GitHub-Event", event)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s delivery: status %d body %s", event, rr.Code, rr.Body.String())
	}
	var reply map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &reply); err != nil {
		t.Fatalf("reply %q: %v", rr.Body.String(), err)
	}
	return reply
}

func exportOf(t *testing.T, cat *store.Catalog) store.Export {
	t.Helper()
	repo, err := cat.Get(testRepoID)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := repo.Export()
	if err != nil {
		t.Fatal(err)
	}
	return exp
}

func fixedHandler(cat *store.Catalog) *webhook.Handler {
	at := time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC)
	return &webhook.Handler{Secret: testSecret, Catalog: cat, Now: func() time.Time { return at }}
}

func TestCommentLifecycle(t *testing.T) {
	cat := openCatalog(t)
	h := fixedHandler(cat)

	deliver(t, h, issueEvent, issuePayload("opened", "Fix the thing", "details", "2026-07-11T00:00:00Z"))
	opened := exportOf(t, cat)
	if opened.Revision != 1 || opened.Issues[0].Rev != 1 {
		t.Fatalf("after open: revision %d, issue rev %d; want 1, 1", opened.Revision, opened.Issues[0].Rev)
	}

	created := commentPayload("created", testComment, "it still breaks", "2026-07-11T00:00:10Z", false)
	if r := deliver(t, h, commentEvent, created); r["changed"] != true {
		t.Fatalf("created reply %v, want changed", r)
	}
	exp := exportOf(t, cat)
	if exp.Revision != 2 {
		t.Fatalf("revision after comment = %d, want 2", exp.Revision)
	}
	is := exp.Issues[0]
	if is.Rev != 2 || len(is.Comments) != 1 {
		t.Fatalf("issue rev %d with %d comments, want rev 2 with 1", is.Rev, len(is.Comments))
	}
	c := is.Comments[0]
	if c.CommentNodeID != testComment || c.CommentID != 456 || c.IssueNodeID != testIssueID ||
		c.Body != "it still breaks" || c.AuthorLogin != "bob" || c.AuthorAssociation != "FIRST_TIME_CONTRIBUTOR" ||
		c.Rev != 2 || c.DeletedAt != "" ||
		c.HTMLURL != "https://github.com/acme/widget/issues/42#issuecomment-456" {
		t.Fatalf("stored comment %+v", c)
	}
	// The comment delivery bumped the issue's updated_at but must not
	// replace its issues-event payload or its content.
	if is.Title != "Fix the thing" || is.RawJSON == "" || is.UpdatedAt != "2026-07-11T00:00:10Z" || is.AuthorAssociation != "OWNER" {
		t.Fatalf("issue after comment %+v", is.Issue)
	}

	// Redelivery of identical content: no change, no new revision.
	if r := deliver(t, h, commentEvent, created); r["changed"] != false {
		t.Fatalf("redelivery reply %v, want unchanged", r)
	}
	if rev := exportOf(t, cat).Revision; rev != 2 {
		t.Fatalf("revision after redelivery = %d, want 2", rev)
	}

	// An edit advances the comment, its issue and the repository.
	deliver(t, h, commentEvent, commentPayload("edited", testComment, "it breaks on Tuesdays", "2026-07-11T00:00:20Z", false))
	exp = exportOf(t, cat)
	if exp.Revision != 3 || exp.Issues[0].Rev != 3 || exp.Issues[0].Comments[0].Body != "it breaks on Tuesdays" {
		t.Fatalf("after edit: revision %d issue rev %d body %q", exp.Revision, exp.Issues[0].Rev, exp.Issues[0].Comments[0].Body)
	}

	// A stale edit (older updated_at) changes nothing.
	if r := deliver(t, h, commentEvent, commentPayload("edited", testComment, "stale text", "2026-07-11T00:00:15Z", false)); r["changed"] != false {
		t.Fatalf("stale edit reply %v", r)
	}
	exp = exportOf(t, cat)
	if exp.Revision != 3 || exp.Issues[0].Comments[0].Body != "it breaks on Tuesdays" {
		t.Fatalf("stale edit applied: revision %d body %q", exp.Revision, exp.Issues[0].Comments[0].Body)
	}

	// Delete leaves a tombstone with the body cleared.
	deliver(t, h, commentEvent, commentPayload("deleted", testComment, "it breaks on Tuesdays", "2026-07-11T00:00:20Z", false))
	exp = exportOf(t, cat)
	c = exp.Issues[0].Comments[0]
	if exp.Revision != 4 || exp.Issues[0].Rev != 4 || c.DeletedAt != "2026-07-12T00:00:00Z" || c.Body != "" || c.RawJSON != "" {
		t.Fatalf("after delete: revision %d issue rev %d comment %+v", exp.Revision, exp.Issues[0].Rev, c)
	}

	// A late redelivery of "created" or a newer edit cannot revive it.
	deliver(t, h, commentEvent, created)
	deliver(t, h, commentEvent, commentPayload("edited", testComment, "revived?", "2026-07-11T00:00:30Z", false))
	exp = exportOf(t, cat)
	if exp.Revision != 4 || exp.Issues[0].Comments[0].DeletedAt == "" || exp.Issues[0].Comments[0].Body != "" {
		t.Fatalf("tombstone revived: revision %d comment %+v", exp.Revision, exp.Issues[0].Comments[0])
	}
}

func TestCommentBeforeIssueDeliveryCreatesBoth(t *testing.T) {
	cat := openCatalog(t)
	h := fixedHandler(cat)
	deliver(t, h, commentEvent, commentPayload("created", testComment, "first word", "2026-07-11T00:00:10Z", false))
	exp := exportOf(t, cat)
	if len(exp.Issues) != 1 || exp.Issues[0].IssueNodeID != testIssueID || len(exp.Issues[0].Comments) != 1 {
		t.Fatalf("export %+v", exp)
	}
	if exp.Issues[0].Rev != exp.Revision {
		t.Fatalf("issue rev %d, revision %d; want equal", exp.Issues[0].Rev, exp.Revision)
	}
	// The issues event arriving afterwards with an older timestamp is stale.
	deliver(t, h, issueEvent, issuePayload("opened", "older title", "details", "2026-07-11T00:00:00Z"))
	if got := exportOf(t, cat).Issues[0].Title; got != "Fix the thing" {
		t.Fatalf("title = %q, want the newer comment-carried title", got)
	}
}

func TestPullRequestCommentIgnored(t *testing.T) {
	cat := openCatalog(t)
	h := fixedHandler(cat)
	if r := deliver(t, h, commentEvent, commentPayload("created", testComment, "lgtm", "2026-07-11T00:00:10Z", true)); r["ignored"] != true {
		t.Fatalf("reply %v, want ignored", r)
	}
	if ids, err := cat.DiscoverRepoIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("repos on disk = %v (err %v), want none", ids, err)
	}
}

func TestOlderIssueDeliveryDoesNotOverwriteNewer(t *testing.T) {
	cat := openCatalog(t)
	h := fixedHandler(cat)
	newer := issuePayload("edited", "new title", "details", "2026-07-11T00:00:05Z")
	deliver(t, h, issueEvent, newer)
	if r := deliver(t, h, issueEvent, issuePayload("opened", "old title", "details", "2026-07-11T00:00:00Z")); r["changed"] != false {
		t.Fatalf("stale reply %v", r)
	}
	exp := exportOf(t, cat)
	if exp.Issues[0].Title != "new title" || exp.Revision != 1 {
		t.Fatalf("title %q revision %d, want new title at 1", exp.Issues[0].Title, exp.Revision)
	}
	// Redelivering the same issue event is a no-op.
	if r := deliver(t, h, issueEvent, newer); r["changed"] != false {
		t.Fatalf("redelivery reply %v", r)
	}
}

func TestDeletedAndTransferredIssuesAreTombstones(t *testing.T) {
	for _, action := range []string{"deleted", "transferred"} {
		t.Run(action, func(t *testing.T) {
			cat := openCatalog(t)
			h := fixedHandler(cat)
			deliver(t, h, issueEvent, issuePayload("opened", "Fix the thing", "details", "2026-07-11T00:00:00Z"))
			deliver(t, h, commentEvent, commentPayload("created", testComment, "more detail", "2026-07-11T00:00:10Z", false))
			deliver(t, h, issueEvent, issuePayload(action, "Fix the thing", "details", "2026-07-11T00:00:20Z"))
			exp := exportOf(t, cat)
			is := exp.Issues[0]
			if is.DeletedAt == "" || is.Title != "" || is.Body != "" || is.RawJSON != "" || is.Rev != exp.Revision || exp.Revision != 3 {
				t.Fatalf("issue after %s: %+v (revision %d)", action, is.Issue, exp.Revision)
			}
			if c := is.Comments[0]; c.DeletedAt == "" || c.Body != "" {
				t.Fatalf("comment of %s issue not cleared: %+v", action, c)
			}
			// Late deliveries for the issue or a new comment change nothing.
			deliver(t, h, issueEvent, issuePayload("edited", "revived?", "x", "2026-07-11T00:00:30Z"))
			deliver(t, h, commentEvent, commentPayload("created", "IC_late", "late", "2026-07-11T00:00:40Z", false))
			exp = exportOf(t, cat)
			if exp.Revision != 3 || exp.Issues[0].Title != "" || len(exp.Issues[0].Comments) != 1 {
				t.Fatalf("tombstone revived after %s: %+v", action, exp)
			}
		})
	}
}

// TestConcurrentDeliveriesOneRepo reproduces sync analysis D1: overlapping
// deliveries for one repository crashed the process in Master.Flush.
func TestConcurrentDeliveriesOneRepo(t *testing.T) {
	cat := openCatalog(t)
	h := fixedHandler(cat)
	deliver(t, h, issueEvent, issuePayload("opened", "Fix the thing", "details", "2026-07-11T00:00:00Z"))
	const workers, perWorker = 8, 25
	var wg sync.WaitGroup
	errs := make(chan string, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				body := commentPayload("created", fmt.Sprintf("IC_%d_%d", w, i), "load", "2026-07-11T00:00:10Z", false)
				req := httptest.NewRequest(http.MethodPost, "/webhook/github", bytes.NewReader(body))
				req.Header.Set("X-Hub-Signature-256", webhook.SignBody(testSecret, body))
				req.Header.Set("X-GitHub-Event", commentEvent)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					errs <- fmt.Sprintf("worker %d delivery %d: %d %s", w, i, rr.Code, rr.Body.String())
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	exp := exportOf(t, cat)
	if n := len(exp.Issues[0].Comments); n != workers*perWorker {
		t.Fatalf("comments = %d, want %d", n, workers*perWorker)
	}
	if exp.Revision != 1+workers*perWorker {
		t.Fatalf("revision = %d, want %d", exp.Revision, 1+workers*perWorker)
	}
}

func TestDeleteOfUnseenCommentIsATombstoneThatAdvances(t *testing.T) {
	cat := openCatalog(t)
	h := fixedHandler(cat)
	deliver(t, h, issueEvent, issuePayload("opened", "Fix the thing", "details", "2026-07-11T00:00:00Z"))
	deliver(t, h, commentEvent, commentPayload("deleted", testComment, "gone", "2026-07-11T00:00:10Z", false))
	exp := exportOf(t, cat)
	c := exp.Issues[0].Comments[0]
	if exp.Revision != 2 || exp.Issues[0].Rev != 2 || c.Rev != 2 || c.DeletedAt == "" || c.Body != "" {
		t.Fatalf("revision %d issue rev %d comment %+v", exp.Revision, exp.Issues[0].Rev, c)
	}
	// The late "created" for it is refused.
	deliver(t, h, commentEvent, commentPayload("created", testComment, "gone", "2026-07-11T00:00:05Z", false))
	if exp := exportOf(t, cat); exp.Revision != 2 || exp.Issues[0].Comments[0].DeletedAt == "" {
		t.Fatalf("tombstone revived: %+v", exp)
	}
}
