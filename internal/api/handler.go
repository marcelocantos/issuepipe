// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package api exposes the authorized Replica surface over HTTP (documented
// converge equivalent for issue tables — 🎯T32/T33). Clients present a
// GitHub user access token; only Masters for repos that token can access
// are visible.
package api

import (
	"encoding/json"
	"errors"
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

	repo, err := h.Catalog.Lookup(repoID)
	if errors.Is(err, store.ErrNoRepo) {
		// Authorized, but nothing delivered yet. Reading must not create a
		// database (sync analysis D8).
		writeJSON(w, exportDTO{RepoID: repoID, Issues: []issueDTO{}})
		return
	}
	if err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	exp, err := repo.Export()
	if err != nil {
		log.Printf("api: export repo %d: %v", repoID, err)
		http.Error(w, "query error", http.StatusInternalServerError)
		return
	}
	out := exportDTO{RepoID: repoID, Revision: exp.Revision, Issues: make([]issueDTO, 0, len(exp.Issues))}
	for _, is := range exp.Issues {
		dto := issueDTO{
			IssueNodeID: is.IssueNodeID,
			RepoID:      is.RepoID,
			RepoNodeID:  is.RepoNodeID,
			Number:      is.Number,
			Title:       is.Title,
			Body:        is.Body,
			State:       is.State,
			LabelsJSON:  is.LabelsJSON,
			AuthorLogin: is.AuthorLogin,
			HTMLURL:     is.HTMLURL,
			UpdatedAt:   is.UpdatedAt,
			Rev:         is.Rev,
			Deleted:     is.DeletedAt != "",
			Comments:    make([]commentDTO, 0, len(is.Comments)),
		}
		for _, c := range is.Comments {
			dto.Comments = append(dto.Comments, commentDTO{
				CommentNodeID: c.CommentNodeID,
				CommentID:     c.CommentID,
				AuthorLogin:   c.AuthorLogin,
				Body:          c.Body,
				HTMLURL:       c.HTMLURL,
				CreatedAt:     c.CreatedAt,
				UpdatedAt:     c.UpdatedAt,
				Deleted:       c.DeletedAt != "",
				Rev:           c.Rev,
			})
		}
		out.Issues = append(out.Issues, dto)
	}
	writeJSON(w, out)
}

// exportDTO is the body of GET /v1/repos/{id}/issues. revision rises by one
// each time stored content in the repository changes; each issue's rev is
// the revision at which it or one of its comments last changed.
type exportDTO struct {
	RepoID   int64      `json:"repo_id"`
	Revision int64      `json:"revision"`
	Issues   []issueDTO `json:"issues"`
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
	Rev         int64  `json:"rev"`
	// Deleted marks a tombstone: the issue was deleted or transferred away.
	Deleted  bool         `json:"deleted"`
	Comments []commentDTO `json:"comments"`
}

type commentDTO struct {
	CommentNodeID string `json:"comment_node_id"`
	CommentID     int64  `json:"comment_id"`
	AuthorLogin   string `json:"author_login"`
	Body          string `json:"body"`
	HTMLURL       string `json:"html_url"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	Deleted       bool   `json:"deleted"`
	Rev           int64  `json:"rev"`
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
