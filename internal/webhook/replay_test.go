// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/webhook"
)

// GitHub signs the body only: no timestamp and no delivery id. A captured
// delivery therefore verifies forever. Replaying it after a later event
// must not put the issue back in its earlier state.
func TestHandlerReplayedOlderDeliveryDoesNotRollBack(t *testing.T) {
	cat := openCatalog(t)
	const secret = "fake-secret-for-tests"
	h := &webhook.Handler{Secret: secret, Catalog: cat}

	opened := []byte(sampleIssuesEvent)
	closed := []byte(strings.NewReplacer(
		`"action": "opened"`, `"action": "closed"`,
		`"state": "open"`, `"state": "closed"`,
		`"updated_at": "2026-07-11T00:00:00Z"`, `"updated_at": "2026-07-12T00:00:00Z"`,
	).Replace(sampleIssuesEvent))
	if bytes.Equal(opened, closed) {
		t.Fatal("fixture replacement did not apply")
	}

	// Signed here with crypto/hmac rather than SignBody, so the test does
	// not depend on the verifier's own construction.
	post := func(body []byte) {
		t.Helper()
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req := httptest.NewRequest(http.MethodPost, "/webhook/github", bytes.NewReader(body))
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Event", "issues")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
		}
	}
	post(opened)
	post(closed)
	post(opened) // the replay

	repo, err := cat.Get(99112233)
	if err != nil {
		t.Fatal(err)
	}
	issue, ok, err := repo.GetIssue("I_kwDOABCD123")
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if issue.State != "closed" || issue.UpdatedAt != "2026-07-12T00:00:00Z" || issue.RawJSON != string(closed) {
		t.Fatalf("replayed delivery rolled the issue back: state=%q updated_at=%q", issue.State, issue.UpdatedAt)
	}
}
