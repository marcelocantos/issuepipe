// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package connect links a GitHub repository to the relay in one idempotent
// step: it makes sure the repository has exactly one webhook delivering
// every event to the cloud ingest, adds the repository to the laptop
// daemon's readable set, and backfills the issues and comments that existed
// before the link (the relay only carries events from then on).
package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// LegacyHookURLs are earlier receivers whose hooks connect repoints to the
// ingest instead of adding a second hook.
var LegacyHookURLs = []string{"https://issuepipe.fly.dev/webhook/github"}

// ErrBadRepo is returned for a name that is not owner/name.
var ErrBadRepo = errors.New("repo must be owner/name")

// ErrNotFound is returned when GitHub does not show the repository to the
// token (it does not exist, or is private to someone else).
var ErrNotFound = errors.New("repository not found or not visible to the GitHub token")

// ErrNotAdmin is returned when the GitHub token cannot manage the
// repository's webhooks. Nothing is changed.
var ErrNotAdmin = errors.New("no admin access to the repository's webhooks")

var repoName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// Result is what Connect did.
type Result struct {
	RepoID   int64  `json:"repo_id"`
	Repo     string `json:"repo"`
	Revision int64  `json:"revision"`
	// Hook is "created", "updated" (an existing hook was refreshed or
	// repointed) and DuplicatesRemoved counts extra relay hooks deleted.
	Hook              string `json:"hook"`
	DuplicatesRemoved int    `json:"duplicates_removed"`
}

// Linker performs Connect. Calls are serialized.
type Linker struct {
	GitHub *GitHub
	// IngestURL is the cloud ingest's public URL.
	IngestURL string
	// Secret returns the current webhook secret.
	Secret func(ctx context.Context) (string, error)
	// Repos is the daemon's persisted readable set.
	Repos *RepoSet
	// Backfill lists the repository's existing issues and comments into
	// the local store.
	Backfill func(ctx context.Context, repoID int64) error
	// Revision reads the repository's revision after backfill.
	Revision func(repoID int64) (int64, error)

	mu sync.Mutex
}

// Connect links repo ("owner/name"). Repeating it leaves one hook, the same
// readable set, and the same revision.
func (l *Linker) Connect(ctx context.Context, repo string) (Result, error) {
	if !repoName.MatchString(repo) {
		return Result{}, ErrBadRepo
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	var info struct {
		ID          int64  `json:"id"`
		FullName    string `json:"full_name"`
		Permissions struct {
			Admin bool `json:"admin"`
		} `json:"permissions"`
	}
	if err := l.GitHub.do(ctx, http.MethodGet, "/repos/"+repo, nil, &info); err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return Result{}, fmt.Errorf("%s: %w", repo, ErrNotFound)
		}
		return Result{}, fmt.Errorf("look up %s: %w", repo, err)
	}
	if !info.Permissions.Admin {
		return Result{}, fmt.Errorf("%s: %w", info.FullName, ErrNotAdmin)
	}
	res := Result{RepoID: info.ID, Repo: info.FullName}

	var hooks []struct {
		ID     int64 `json:"id"`
		Config struct {
			URL string `json:"url"`
		} `json:"config"`
	}
	if err := l.GitHub.do(ctx, http.MethodGet, "/repos/"+info.FullName+"/hooks?per_page=100", nil, &hooks); err != nil {
		return Result{}, fmt.Errorf("list hooks of %s: %w", info.FullName, err)
	}
	var ours []int64
	for _, h := range hooks {
		if h.Config.URL == l.IngestURL || isLegacy(h.Config.URL) {
			ours = append(ours, h.ID)
		}
	}
	secret, err := l.Secret(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("webhook secret: %w", err)
	}
	spec := map[string]any{
		"active": true,
		"events": []string{"*"},
		"config": map[string]any{
			"url": l.IngestURL, "content_type": "json", "insecure_ssl": "0", "secret": secret,
		},
	}
	if len(ours) == 0 {
		spec["name"] = "web"
		if err := l.GitHub.do(ctx, http.MethodPost, "/repos/"+info.FullName+"/hooks", spec, nil); err != nil {
			return Result{}, fmt.Errorf("create hook on %s: %w", info.FullName, err)
		}
		res.Hook = "created"
	} else {
		// Refresh the first (repointing a legacy one); the secret cannot be
		// read back from GitHub, so it is always rewritten.
		if err := l.GitHub.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/hooks/%d", info.FullName, ours[0]), spec, nil); err != nil {
			return Result{}, fmt.Errorf("update hook on %s: %w", info.FullName, err)
		}
		res.Hook = "updated"
		for _, id := range ours[1:] {
			if err := l.GitHub.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/hooks/%d", info.FullName, id), nil, nil); err != nil {
				return Result{}, fmt.Errorf("remove duplicate hook %d on %s: %w", id, info.FullName, err)
			}
			res.DuplicatesRemoved++
		}
	}

	if err := l.Repos.Add(info.ID, info.FullName); err != nil {
		return Result{}, fmt.Errorf("record %s: %w", info.FullName, err)
	}
	if err := l.Backfill(ctx, info.ID); err != nil {
		return Result{}, fmt.Errorf("backfill %s: %w", info.FullName, err)
	}
	if res.Revision, err = l.Revision(info.ID); err != nil {
		return Result{}, err
	}
	return res, nil
}

func isLegacy(url string) bool {
	for _, u := range LegacyHookURLs {
		if url == u {
			return true
		}
	}
	return false
}

// GitHub is a minimal REST client.
type GitHub struct {
	// BaseURL defaults to https://api.github.com.
	BaseURL string
	HTTP    *http.Client
	Token   func(ctx context.Context) (string, error)
}

// StatusError is a non-2xx GitHub answer.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string { return fmt.Sprintf("github status %d: %s", e.Status, e.Body) }

func (g *GitHub) do(ctx context.Context, method, path string, in, out any) error {
	base := g.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	token, err := g.Token(ctx)
	if err != nil {
		return fmt.Errorf("github token: %w", err)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxErrBody = 512
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		// GitHub answers 404 rather than 403 for hooks on a repository the
		// token cannot administer.
		if strings.Contains(path, "/hooks") && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound) {
			return fmt.Errorf("%w (%v)", ErrNotAdmin, &StatusError{resp.StatusCode, string(msg)})
		}
		return &StatusError{resp.StatusCode, string(msg)}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
