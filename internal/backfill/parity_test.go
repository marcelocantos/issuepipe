// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/webhook"
)

const parityWebhook = `{
  "action": "opened",
  "issue": {
    "node_id": "I_1",
    "number": 1,
    "title": "issue",
    "body": "details",
    "state": "open",
    "html_url": "https://github.com/acme/widget/issues/1",
    "updated_at": "2026-07-11T00:00:00Z",
    "user": {"login": "alice"},
    "labels": [{"name": "bug"}]
  },
  "repository": {"id": 555, "node_id": "R_kgDOABCDxyz"}
}`

const parityList = `[{
  "node_id": "I_1",
  "number": 1,
  "title": "issue",
  "body": "details",
  "state": "open",
  "html_url": "https://github.com/acme/widget/issues/1",
  "updated_at": "2026-07-11T00:00:00Z",
  "user": {"login": "alice"},
  "labels": [{"name": "bug"}],
  "repository": {"id": 555, "node_id": "R_kgDOABCDxyz"}
}]`

func TestWebhookAndListIssuesMatchColumns(t *testing.T) {
	fromHook, err := webhook.ParseIssuesEvent([]byte(parityWebhook))
	if err != nil || fromHook == nil {
		t.Fatalf("parse: issue=%v err=%v", fromHook, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write([]byte(parityList))
	}))
	t.Cleanup(srv.Close)
	c := &GitHubAppClient{
		BaseURL: srv.URL,
		HTTP:    srv.Client(),
		Token: func(context.Context, int64) (string, error) {
			return "tok", nil
		},
	}
	got, err := c.ListIssues(context.Background(), 555)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("list issues = %d", len(got))
	}
	listed := got[0]
	hook := *fromHook
	hook.RawJSON = ""
	listed.RawJSON = ""
	if listed != hook {
		t.Fatalf("columns differ\nlist: %+v\nhook: %+v", listed, hook)
	}
}

func TestListIssuesReturnsMarshalError(t *testing.T) {
	// Call 1 is the labels encoding and call 2 is the raw issue encoding.
	// Each must surface a failure; ignoring either stores an empty string.
	for _, failOn := range []int{1, 2} {
		t.Run(fmt.Sprintf("call-%d", failOn), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") != "1" {
					_, _ = w.Write([]byte("[]"))
					return
				}
				_, _ = w.Write([]byte(parityList))
			}))
			t.Cleanup(srv.Close)
			orig := marshalJSON
			calls := 0
			marshalJSON = func(v any) ([]byte, error) {
				calls++
				if calls == failOn {
					return nil, errors.New("marshal failed")
				}
				return json.Marshal(v)
			}
			t.Cleanup(func() { marshalJSON = orig })
			c := &GitHubAppClient{
				BaseURL: srv.URL,
				HTTP:    srv.Client(),
				Token: func(context.Context, int64) (string, error) {
					return "tok", nil
				},
			}
			got, err := c.ListIssues(context.Background(), 555)
			if err == nil {
				t.Fatalf("marshal error stored as an issue: %+v", got)
			}
		})
	}
}
