// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package auth resolves GitHub user identity and repository access for
// Replica connections (🎯T32). No local ACLs: the Master mirrors GitHub's
// own permissions via the caller's user access token (PAT or App
// user-to-server token). Tokens are not persisted beyond the request /
// short-lived cache entry.
package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// User is the stable GitHub identity for a connecting Replica.
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// GitHub resolves identity and repo access from a user access token.
type GitHub struct {
	// BaseURL defaults to https://api.github.com.
	BaseURL string
	// HTTP is optional; defaults to http.DefaultClient.
	HTTP *http.Client
	// TTL for cached repo-access sets (default 60s).
	TTL time.Duration

	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	user    User
	repoIDs map[int64]struct{}
	until   time.Time
}

func (g *GitHub) base() string {
	if g.BaseURL != "" {
		return g.BaseURL
	}
	return "https://api.github.com"
}

func (g *GitHub) client() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return http.DefaultClient
}

func (g *GitHub) ttl() time.Duration {
	if g.TTL > 0 {
		return g.TTL
	}
	return 60 * time.Second
}

// Resolve authenticates token and returns the user plus the set of
// repository numeric IDs the user can currently access (public + private
// via GET /user/repos). Empty token fails.
func (g *GitHub) Resolve(ctx context.Context, token string) (User, map[int64]struct{}, error) {
	if token == "" {
		return User{}, nil, fmt.Errorf("empty token")
	}
	g.mu.Lock()
	if g.cache == nil {
		g.cache = make(map[string]cacheEntry)
	}
	if e, ok := g.cache[token]; ok && time.Now().Before(e.until) {
		// copy map
		ids := make(map[int64]struct{}, len(e.repoIDs))
		for id := range e.repoIDs {
			ids[id] = struct{}{}
		}
		user := e.user
		g.mu.Unlock()
		return user, ids, nil
	}
	g.mu.Unlock()

	user, err := g.fetchUser(ctx, token)
	if err != nil {
		return User{}, nil, err
	}
	ids, err := g.fetchRepoIDs(ctx, token)
	if err != nil {
		return User{}, nil, err
	}

	g.mu.Lock()
	g.cache[token] = cacheEntry{
		user:    user,
		repoIDs: ids,
		until:   time.Now().Add(g.ttl()),
	}
	g.mu.Unlock()
	return user, ids, nil
}

// CanAccess reports whether token may read repoID.
func (g *GitHub) CanAccess(ctx context.Context, token string, repoID int64) (bool, User, error) {
	user, ids, err := g.Resolve(ctx, token)
	if err != nil {
		return false, User{}, err
	}
	_, ok := ids[repoID]
	return ok, user, nil
}

// Invalidate drops cache for token (e.g. after 401).
func (g *GitHub) Invalidate(token string) {
	g.mu.Lock()
	delete(g.cache, token)
	g.mu.Unlock()
}

func (g *GitHub) fetchUser(ctx context.Context, token string) (User, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base()+"/user", nil)
	if err != nil {
		return User{}, err
	}
	g.setHeaders(req, token)
	resp, err := g.client().Do(req)
	if err != nil {
		return User{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return User{}, fmt.Errorf("github 401: invalid token")
	}
	if resp.StatusCode != http.StatusOK {
		return User{}, fmt.Errorf("github /user status %d", resp.StatusCode)
	}
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil {
		return User{}, err
	}
	if u.ID == 0 {
		return User{}, fmt.Errorf("github user missing id")
	}
	return User{ID: u.ID, Login: u.Login}, nil
}

func (g *GitHub) fetchRepoIDs(ctx context.Context, token string) (map[int64]struct{}, error) {
	ids := make(map[int64]struct{})
	page := 1
	for {
		u, err := url.Parse(g.base() + "/user/repos")
		if err != nil {
			return nil, err
		}
		q := u.Query()
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		q.Set("affiliation", "owner,collaborator,organization_member")
		u.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		g.setHeaders(req, token)
		resp, err := g.client().Do(req)
		if err != nil {
			return nil, err
		}
		var repos []struct {
			ID int64 `json:"id"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&repos)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("github 401: invalid token")
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("github /user/repos status %d", resp.StatusCode)
		}
		if decErr != nil {
			return nil, decErr
		}
		if len(repos) == 0 {
			break
		}
		for _, r := range repos {
			ids[r.ID] = struct{}{}
		}
		if len(repos) < 100 {
			break
		}
		page++
	}
	return ids, nil
}

func (g *GitHub) setHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
}

// BearerToken extracts the Authorization: Bearer value.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) > len(p) && (h[:7] == "Bearer " || h[:7] == "bearer ") {
		return h[len(p):]
	}
	// Also accept X-GitHub-Token for simple clients.
	if t := r.Header.Get("X-GitHub-Token"); t != "" {
		return t
	}
	return ""
}
