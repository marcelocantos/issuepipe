// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/api"
	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/store"
)

func TestExportScopedByToken(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	// Seed two repo Masters.
	for _, id := range []int64{100, 300} {
		repo, err := cat.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.UpsertIssue(store.Issue{
			IssueNodeID: "I_" + itoa(id),
			RepoID:      id,
			RepoNodeID:  "R",
			Number:      1,
			Title:       "t",
			State:       "open",
			LabelsJSON:  "[]",
			UpdatedAt:   "t",
			RawJSON:     "{}",
		}); err != nil {
			t.Fatal(err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		tok := auth.BearerToken(r)
		if tok == "ghp_alicealicealicealicealiceal" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
			return
		}
		http.Error(w, "no", 401)
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if auth.BearerToken(r) == "ghp_alicealicealicealicealiceal" {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}})
			return
		}
		http.Error(w, "no", 401)
	})
	mux.HandleFunc("/repositories/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	ghSrv := httptest.NewServer(mux)
	t.Cleanup(ghSrv.Close)

	h := &api.Handler{
		Catalog: cat,
		GitHub:  &auth.GitHub{BaseURL: ghSrv.URL, HTTP: ghSrv.Client()},
	}

	// Alice can list only 100 among Masters she can access.
	req := httptest.NewRequest(http.MethodGet, "/v1/repos", nil)
	req.Header.Set("Authorization", "Bearer ghp_alicealicealicealicealiceal")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("repos status %d %s", rr.Code, rr.Body.String())
	}
	var list struct {
		Repos []int64 `json:"repos"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Repos) != 1 || list.Repos[0] != 100 {
		t.Fatalf("repos=%v", list.Repos)
	}

	// Forbidden for 300.
	req = httptest.NewRequest(http.MethodGet, "/v1/repos/300/issues", nil)
	req.Header.Set("Authorization", "Bearer ghp_alicealicealicealicealiceal")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("want 403 got %d", rr.Code)
	}

	// Allowed for 100.
	req = httptest.NewRequest(http.MethodGet, "/v1/repos/100/issues", nil)
	req.Header.Set("Authorization", "Bearer ghp_alicealicealicealicealiceal")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("issues status %d %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Issues []map[string]any `json:"issues"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Issues) != 1 {
		t.Fatalf("issues=%v", body.Issues)
	}

	// No token.
	req = httptest.NewRequest(http.MethodGet, "/v1/repos", nil)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 401 {
		t.Fatalf("want 401 got %d", rr.Code)
	}
}

func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}

// Appearing in /user/repos is not access: the issues probe with the caller's
// own token decides.
func TestRepoInListingButIssuesProbeDeniedIsForbidden(t *testing.T) {
	const tok = "ghp_alicealicealicealicealiceal"
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 100}})
	})
	mux.HandleFunc("/repositories/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Not Found", http.StatusNotFound)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	cat, err := store.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	h := &api.Handler{Catalog: cat, GitHub: &auth.GitHub{BaseURL: gh.URL, HTTP: gh.Client()}}
	req := httptest.NewRequest(http.MethodGet, "/v1/repos/100/issues", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rr.Code)
	}
}
