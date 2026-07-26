// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package api exposes the authorized Replica surface over HTTP (documented
// converge equivalent for issue tables — 🎯T32/T33). Clients present a
// GitHub user access token; only Masters for repos that token can access
// are visible.
package api

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// Handler serves /v1/* Replica APIs.
type Handler struct {
	Catalog *store.Catalog
	GitHub  *auth.GitHub
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	if path == "" {
		path = "/"
	}
	token := auth.BearerToken(r)
	if token == "" {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}
	user, allowed, err := h.GitHub.Resolve(r.Context(), token)
	if err != nil {
		log.Printf("auth: %v", err)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch {
	case r.Method == http.MethodGet && (path == "/me" || path == "/me/"):
		writeJSON(w, map[string]any{"id": user.ID, "login": user.Login})
	case r.Method == http.MethodGet && (path == "/repos" || path == "/repos/"):
		h.listRepos(w, allowed)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/repos/"):
		h.repoIssues(w, r, path, allowed)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) listRepos(w http.ResponseWriter, allowed map[int64]struct{}) {
	onDisk, err := h.Catalog.DiscoverRepoIDs()
	if err != nil {
		http.Error(w, "catalog error", http.StatusInternalServerError)
		return
	}
	// Also include currently open.
	seen := make(map[int64]struct{})
	var out []int64
	for _, id := range onDisk {
		if _, ok := allowed[id]; ok {
			if _, s := seen[id]; !s {
				out = append(out, id)
				seen[id] = struct{}{}
			}
		}
	}
	for _, id := range h.Catalog.ListOpen() {
		if _, ok := allowed[id]; ok {
			if _, s := seen[id]; !s {
				out = append(out, id)
				seen[id] = struct{}{}
			}
		}
	}
	if out == nil {
		out = []int64{}
	}
	writeJSON(w, map[string]any{"repos": out})
}

func (h *Handler) repoIssues(w http.ResponseWriter, r *http.Request, path string, allowed map[int64]struct{}) {
	// /repos/{id}/issues or /repos/{id}
	rest := strings.TrimPrefix(path, "/repos/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 1 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	repoID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "bad repo id", http.StatusBadRequest)
		return
	}
	if _, ok := allowed[repoID]; !ok {
		// Do not leak existence of unauthorized Masters via 404 vs 403 —
		// always 403 when not in authorized set.
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// Require .../issues for the export (or bare repo id also exports).
	if len(parts) > 1 && parts[1] != "issues" {
		http.NotFound(w, r)
		return
	}

	repo, err := h.Catalog.Get(repoID)
	if err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	issues, err := listAllIssues(repo)
	if err != nil {
		http.Error(w, "query error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"repo_id": repoID,
		"issues":  issues,
	})
}

type issueDTO struct {
	IssueNodeID string `json:"issue_node_id"`
	RepoID      int64  `json:"repo_id"`
	RepoNodeID  string `json:"repo_node_id"`
	Number      int64  `json:"number"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	State       string `json:"state"`
	LabelsJSON  string `json:"labels_json"`
	AuthorLogin string `json:"author_login"`
	HTMLURL     string `json:"html_url"`
	UpdatedAt   string `json:"updated_at"`
}

func listAllIssues(repo *store.RepoDB) ([]issueDTO, error) {
	res, err := repo.DB.Query(
		`SELECT issue_node_id, repo_id, repo_node_id, number, title, body, state,
		        labels_json, author_login, html_url, updated_at
		 FROM issues ORDER BY number`,
	)
	if err != nil {
		return nil, err
	}
	out := make([]issueDTO, 0, len(res.Rows))
	for _, row := range res.Rows {
		out = append(out, issueDTO{
			IssueNodeID: asString(row[0]),
			RepoID:      asInt64(row[1]),
			RepoNodeID:  asString(row[2]),
			Number:      asInt64(row[3]),
			Title:       asString(row[4]),
			Body:        asString(row[5]),
			State:       asString(row[6]),
			LabelsJSON:  asString(row[7]),
			AuthorLogin: asString(row[8]),
			HTMLURL:     asString(row[9]),
			UpdatedAt:   asString(row[10]),
		})
	}
	return out, nil
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return fmt.Sprint(t)
	}
}

func asInt64(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case float64:
		return int64(t)
	case int:
		return int64(t)
	default:
		return 0
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
