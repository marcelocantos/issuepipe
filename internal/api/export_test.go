// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// fakeGitHub authorizes token "alice" for repos 100 and 777.
func fakeGitHub(t *testing.T) *auth.GitHub {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if auth.BearerToken(r) != "ghp_alicealicealicealicealiceal" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}, {"id": 777}})
	})
	mux.HandleFunc("/repositories/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client()}
}

func get(t *testing.T, h http.Handler, path string) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer ghp_alicealicealicealicealiceal")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
	}
	return rr.Body.Bytes()
}

func TestExportCarriesCommentsRevisionAndTombstones(t *testing.T) {
	cat, err := store.OpenCatalog(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	repo, err := cat.Get(100)
	if err != nil {
		t.Fatal(err)
	}
	issue := store.Issue{
		IssueNodeID: "I_1", RepoID: 100, RepoNodeID: "R_100", Number: 1, Title: "broken",
		Body: "steps", State: "open", LabelsJSON: `["bug"]`, AuthorLogin: "alice", AuthorAssociation: "OWNER",
		HTMLURL: "https://github.com/acme/widget/issues/1", UpdatedAt: "2026-07-11T00:00:00Z",
	}
	if err := repo.UpsertIssue(issue); err != nil {
		t.Fatal(err)
	}
	for _, c := range []store.Comment{
		{CommentNodeID: "IC_a", CommentID: 11, IssueNodeID: "I_1", RepoID: 100, AuthorLogin: "bob", AuthorAssociation: "NONE", Body: "me too",
			HTMLURL: "https://github.com/acme/widget/issues/1#issuecomment-11", CreatedAt: "2026-07-11T00:01:00Z", UpdatedAt: "2026-07-11T00:01:00Z"},
		{CommentNodeID: "IC_b", CommentID: 12, IssueNodeID: "I_1", RepoID: 100, AuthorLogin: "carol", AuthorAssociation: "CONTRIBUTOR", Body: "oops",
			HTMLURL: "https://github.com/acme/widget/issues/1#issuecomment-12", CreatedAt: "2026-07-11T00:02:00Z", UpdatedAt: "2026-07-11T00:02:00Z"},
	} {
		if _, err := repo.ApplyComment(store.Issue{}, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.TombstoneComment(store.Issue{}, store.Comment{CommentNodeID: "IC_b", IssueNodeID: "I_1"}, "2026-07-11T00:03:00Z"); err != nil {
		t.Fatal(err)
	}

	h := &api.Handler{Catalog: cat, GitHub: fakeGitHub(t)}
	var got map[string]any
	if err := json.Unmarshal(get(t, h, "/v1/repos/100/issues"), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"repo_id":  float64(100),
		"revision": float64(4),
		"issues": []any{map[string]any{
			"issue_node_id": "I_1", "repo_id": float64(100), "repo_node_id": "R_100", "number": float64(1),
			"title": "broken", "body": "steps", "state": "open", "labels_json": `["bug"]`,
			"author_login": "alice", "author_association": "OWNER", "html_url": "https://github.com/acme/widget/issues/1",
			"updated_at": "2026-07-11T00:00:00Z", "rev": float64(4), "deleted": false,
			"comments": []any{
				map[string]any{"comment_node_id": "IC_a", "comment_id": float64(11), "author_login": "bob", "author_association": "NONE",
					"body": "me too", "html_url": "https://github.com/acme/widget/issues/1#issuecomment-11",
					"created_at": "2026-07-11T00:01:00Z", "updated_at": "2026-07-11T00:01:00Z",
					"deleted": false, "rev": float64(2)},
				map[string]any{"comment_node_id": "IC_b", "comment_id": float64(12), "author_login": "carol", "author_association": "CONTRIBUTOR",
					"body": "", "html_url": "https://github.com/acme/widget/issues/1#issuecomment-12",
					"created_at": "2026-07-11T00:02:00Z", "updated_at": "2026-07-11T00:02:00Z",
					"deleted": true, "rev": float64(4)},
			},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("export:\n%s", gotJSON)
	}
}

func TestExportOfUndeliveredRepoCreatesNothing(t *testing.T) {
	cat, err := store.OpenCatalog(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	h := &api.Handler{Catalog: cat, GitHub: fakeGitHub(t)}
	var got map[string]any
	if err := json.Unmarshal(get(t, h, "/v1/repos/777/issues"), &got); err != nil {
		t.Fatal(err)
	}
	if got["revision"] != float64(0) || len(got["issues"].([]any)) != 0 {
		t.Fatalf("export %v", got)
	}
	if ids, err := cat.DiscoverRepoIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("repos on disk = %v (err %v), want none", ids, err)
	}
}
