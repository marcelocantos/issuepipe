// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package api exposes the authorized Replica surface over HTTP (documented
// converge equivalent for issue tables — 🎯T32/T33). Clients present a
// GitHub user access token; only Masters for repos that token can access
// are visible.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/ratelog"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// Handler serves /v1/* Replica APIs.
type Handler struct {
	Catalog *store.Catalog
	// GitHub authorizes callers by their GitHub token. Unused when Local
	// is set.
	GitHub *auth.GitHub
	// Local, when set, replaces GitHub authorization with a fixed local
	// bearer token and a configured set of repositories. The laptop daemon
	// uses it so reads keep working while the laptop is offline.
	Local *LocalAuth
	// MaxWait bounds a wait_after long-poll. Default 60s.
	MaxWait time.Duration
	// ProbeBudget bounds the time one request spends on GitHub access
	// probes. Default 20 s.
	ProbeBudget time.Duration
}

// LocalAuth is single-user authorization for the laptop daemon.
type LocalAuth struct {
	Token string
	// Repos returns the repository ids callers may read, whether or not
	// any delivery for them has arrived yet. It is called per request, so
	// a connect takes effect without a restart.
	Repos func() map[int64]struct{}
	// Connector, when set, serves POST /v1/connect.
	Connector Connector
}

// Connector links a GitHub repository ("owner/name") to the relay and
// returns a JSON-encodable result.
type Connector interface {
	Connect(ctx context.Context, repo string) (any, error)
}

// ConnectError lets a Connector choose the HTTP status of a failure.
type ConnectError struct {
	Status int
	Err    error
}

func (e *ConnectError) Error() string { return e.Err.Error() }
func (e *ConnectError) Unwrap() error { return e.Err }

// FixedRepos is a constant LocalAuth.Repos.
func FixedRepos(ids ...int64) func() map[int64]struct{} {
	m := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		m[id] = struct{}{}
	}
	return func() map[int64]struct{} { return m }
}

// authLog limits the log lines a stranger can trigger by sending bad tokens.
var authLog ratelog.RateLog

const defaultMaxWait = 60 * time.Second

const defaultProbeBudget = 20 * time.Second

func (h *Handler) probeBudget() time.Duration {
	if h.ProbeBudget > 0 {
		return h.ProbeBudget
	}
	return defaultProbeBudget
}

// authFailed answers a failed GitHub lookup. Only GitHub's own rejection (or
// a token that cannot be one) is 401: a replica that sees 401 may throw its
// token away, so a slow or failing GitHub, or this Master protecting itself,
// must say retry instead.
func authFailed(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, auth.ErrUnauthorized), errors.Is(err, auth.ErrBadToken):
		authLog.Printf("%s: %v", what, err)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case errors.Is(err, auth.ErrBusy):
		w.Header().Set("Retry-After", "2")
		http.Error(w, err.Error()+"; retry shortly", http.StatusServiceUnavailable)
	case errors.Is(err, context.DeadlineExceeded):
		w.Header().Set("Retry-After", "2")
		http.Error(w, "GitHub is slow to answer; retry shortly", http.StatusServiceUnavailable)
	case errors.Is(err, context.Canceled):
		// The client went away; nobody reads the answer.
	default:
		authLog.Printf("%s: %v", what, err)
		http.Error(w, "GitHub lookup failed; retry shortly", http.StatusBadGateway)
	}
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
	var user auth.User
	var allowed map[int64]struct{}
	if h.Local != nil {
		if subtle.ConstantTimeCompare([]byte(token), []byte(h.Local.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		user, allowed = auth.User{Login: "local"}, h.Local.Repos()
	} else {
		var err error
		user, allowed, err = h.GitHub.Resolve(r.Context(), token, auth.ClientSource(r))
		if err != nil {
			authFailed(w, "auth", err)
			return
		}
	}

	switch {
	case r.Method == http.MethodGet && (path == "/me" || path == "/me/"):
		writeJSON(w, map[string]any{"id": user.ID, "login": user.Login})
	case path == "/connect" && h.Local != nil && h.Local.Connector != nil:
		h.connect(w, r)
	case r.Method == http.MethodGet && (path == "/repos" || path == "/repos/"):
		h.listRepos(w, r, token, allowed)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/repos/"):
		h.repoIssues(w, r, path, token, allowed)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) listRepos(w http.ResponseWriter, r *http.Request, token string, allowed map[int64]struct{}) {
	if h.Local != nil {
		// Configured repositories are readable before their first delivery.
		out := make([]int64, 0, len(allowed))
		for id := range allowed {
			out = append(out, id)
		}
		sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
		writeJSON(w, map[string]any{"repos": out})
		return
	}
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
	// Appearing in /user/repos is not proof of access: probe each candidate
	// with the caller's own token (cached per token and repository). The
	// probes as a whole are bounded; ones still running when the bound is
	// reached finish in the background and are cached for the retry.
	ctx, cancel := context.WithTimeout(r.Context(), h.probeBudget())
	defer cancel()
	readable := out[:0]
	for _, id := range out {
		ok, err := h.GitHub.CanReadIssues(ctx, token, id)
		if err != nil {
			authFailed(w, "probe repo "+strconv.FormatInt(id, 10), err)
			return
		}
		if ok {
			readable = append(readable, id)
		}
	}
	out = readable
	if out == nil {
		out = []int64{}
	}
	writeJSON(w, map[string]any{"repos": out})
}

func (h *Handler) repoIssues(w http.ResponseWriter, r *http.Request, path, token string, allowed map[int64]struct{}) {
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
	if h.Local == nil {
		// "Appears in /user/repos" is not access: ask GitHub for the repo's
		// issues with the caller's token (cached).
		ctx, cancel := context.WithTimeout(r.Context(), h.probeBudget())
		ok, err := h.GitHub.CanReadIssues(ctx, token, repoID)
		cancel()
		if err != nil {
			authFailed(w, "probe repo "+strconv.FormatInt(repoID, 10), err)
			return
		}
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	// Require .../issues for the export (or bare repo id also exports).
	if len(parts) > 1 && parts[1] != "issues" {
		http.NotFound(w, r)
		return
	}

	if v := r.URL.Query().Get("wait_after"); v != "" {
		after, err := strconv.ParseInt(v, 10, 64)
		if err != nil || after < 0 {
			http.Error(w, "bad wait_after", http.StatusBadRequest)
			return
		}
		if !h.waitForRevision(r, repoID, after) {
			return // client went away
		}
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

			AuthorAssociation: is.AuthorAssociation,
			HTMLURL:           is.HTMLURL,
			UpdatedAt:         is.UpdatedAt,
			Rev:               is.Rev,
			Deleted:           is.DeletedAt != "",
			Comments:          make([]commentDTO, 0, len(is.Comments)),
		}
		for _, c := range is.Comments {
			dto.Comments = append(dto.Comments, commentDTO{
				CommentNodeID: c.CommentNodeID,
				CommentID:     c.CommentID,
				AuthorLogin:   c.AuthorLogin,

				AuthorAssociation: c.AuthorAssociation,
				Body:              c.Body,
				HTMLURL:           c.HTMLURL,
				CreatedAt:         c.CreatedAt,
				UpdatedAt:         c.UpdatedAt,
				Deleted:           c.DeletedAt != "",
				Rev:               c.Rev,
			})
		}
		out.Issues = append(out.Issues, dto)
	}
	writeJSON(w, out)
}

// connect serves POST /v1/connect {"repo":"owner/name"}.
func (h *Handler) connect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	const maxConnectBody = 4 << 10
	var req struct {
		Repo string `json:"repo"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxConnectBody)).Decode(&req); err != nil || req.Repo == "" {
		http.Error(w, `body must be {"repo":"owner/name"}`, http.StatusBadRequest)
		return
	}
	res, err := h.Local.Connector.Connect(r.Context(), req.Repo)
	if err != nil {
		status := http.StatusBadGateway
		var ce *ConnectError
		if errors.As(err, &ce) {
			status = ce.Status
		}
		log.Printf("api: connect %s: %v", req.Repo, err)
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, res)
}

// waitForRevision blocks until the repository's revision exceeds after, or
// MaxWait passes, or the client disconnects (false). The caller then answers
// with the normal export either way, so a long-poll that times out looks
// exactly like an ordinary read.
func (h *Handler) waitForRevision(r *http.Request, repoID, after int64) bool {
	maxWait := h.MaxWait
	if maxWait <= 0 {
		maxWait = defaultMaxWait
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	for {
		// Take the channel before reading the revision so a change in
		// between still wakes us.
		changed := h.Catalog.Changed(repoID)
		rev, err := h.revision(repoID)
		if err != nil || rev > after {
			return true // the export reports any error
		}
		select {
		case <-changed:
		case <-timer.C:
			return true
		case <-r.Context().Done():
			return false
		}
	}
}

func (h *Handler) revision(repoID int64) (int64, error) {
	repo, err := h.Catalog.Lookup(repoID)
	if errors.Is(err, store.ErrNoRepo) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return repo.Revision()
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
	// AuthorAssociation is GitHub's author_association (OWNER, MEMBER,
	// COLLABORATOR, CONTRIBUTOR, FIRST_TIME_CONTRIBUTOR, NONE, ...).
	AuthorAssociation string `json:"author_association"`
	HTMLURL           string `json:"html_url"`
	UpdatedAt         string `json:"updated_at"`
	Rev               int64  `json:"rev"`
	// Deleted marks a tombstone: the issue was deleted or transferred away.
	Deleted  bool         `json:"deleted"`
	Comments []commentDTO `json:"comments"`
}

type commentDTO struct {
	CommentNodeID     string `json:"comment_node_id"`
	CommentID         int64  `json:"comment_id"`
	AuthorLogin       string `json:"author_login"`
	AuthorAssociation string `json:"author_association"`
	Body              string `json:"body"`
	HTMLURL           string `json:"html_url"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
	Deleted           bool   `json:"deleted"`
	Rev               int64  `json:"rev"`
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
