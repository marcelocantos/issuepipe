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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	// reads caches the per-repository issues probe (CanReadIssues), keyed
	// by token hash and repository id.
	reads map[readKey]readEntry
	// sem bounds concurrent calls to GitHub made for uncached lookups, so a
	// flood of well-formed fake tokens cannot turn into a flood of GitHub
	// requests (and a rate-limit on the Master's own address).
	semOnce sync.Once
	sem     chan struct{}
}

// Limits on the lookup path. A stranger can send any number of bearer
// tokens; each uncached one costs GitHub calls, so shape is checked first,
// failures are remembered, and concurrency and memory are bounded.
const (
	// maxConcurrentLookups bounds simultaneous uncached lookups.
	maxConcurrentLookups = 8
	// maxCacheEntries bounds each cache; past it, expired entries are
	// dropped and, if that is not enough, the cache is cleared.
	maxCacheEntries = 10000
	// failureTTL is how long a rejected token is remembered. GitHub's own
	// 401 is not going to change for a token in a minute.
	failureTTL = 60 * time.Second
	// transientTTL is how long a GitHub 5xx, network failure or rate limit
	// is remembered, short so a blip does not lock a valid user out.
	transientTTL = 5 * time.Second
	// minTokenLen and maxTokenLen bracket real GitHub tokens: the shortest
	// are 40-character legacy hex tokens, the longest fine-grained
	// github_pat_ tokens (about 93 characters), with headroom.
	minTokenLen = 20
	maxTokenLen = 255
)

// errUnauthorized is GitHub rejecting the token.
var errUnauthorized = errors.New("github 401: invalid token")

// ErrBadToken marks a bearer value that cannot be a GitHub token. No call
// to GitHub is made for it.
var ErrBadToken = errors.New("malformed token")

// ErrBusy means too many uncached lookups are in flight; the caller should
// retry shortly.
var ErrBusy = errors.New("too many concurrent GitHub lookups")

type cacheEntry struct {
	user    User
	repoIDs map[int64]struct{}
	err     error // set for a remembered failure
	until   time.Time
}

type readKey struct {
	token string // hash
	repo  int64
}

type readEntry struct {
	ok    bool
	until time.Time
}

// tokenKey is the cache key for token: its SHA-256, so the raw token is
// never a map key (and never sits in a heap dump of the map).
func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ValidTokenShape reports whether token could be a GitHub token: printable
// token characters only and a plausible length. Real tokens (ghp_, gho_,
// ghu_, ghs_, ghr_, github_pat_ and 40-hex legacy ones) all pass.
func ValidTokenShape(token string) bool {
	if len(token) < minTokenLen || len(token) > maxTokenLen {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func (g *GitHub) acquire() (release func(), err error) {
	g.semOnce.Do(func() { g.sem = make(chan struct{}, maxConcurrentLookups) })
	select {
	case g.sem <- struct{}{}:
		return func() { <-g.sem }, nil
	default:
		return nil, ErrBusy
	}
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
// via GET /user/repos). Empty or malformed tokens fail without calling
// GitHub; failures are cached briefly.
func (g *GitHub) Resolve(ctx context.Context, token string) (User, map[int64]struct{}, error) {
	if token == "" {
		return User{}, nil, fmt.Errorf("empty token")
	}
	if !ValidTokenShape(token) {
		return User{}, nil, ErrBadToken
	}
	key := tokenKey(token)
	g.mu.Lock()
	if g.cache == nil {
		g.cache = make(map[string]cacheEntry)
	}
	if e, ok := g.cache[key]; ok && time.Now().Before(e.until) {
		if e.err != nil {
			g.mu.Unlock()
			return User{}, nil, e.err
		}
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

	release, err := g.acquire()
	if err != nil {
		return User{}, nil, err
	}
	defer release()

	user, ids, err := g.lookup(ctx, token)
	if err != nil {
		ttl := transientTTL
		if errors.Is(err, errUnauthorized) {
			ttl = failureTTL
		}
		g.mu.Lock()
		g.pruneLocked()
		g.cache[key] = cacheEntry{err: err, until: time.Now().Add(ttl)}
		g.mu.Unlock()
		return User{}, nil, err
	}

	g.mu.Lock()
	g.pruneLocked()
	g.cache[key] = cacheEntry{
		user:    user,
		repoIDs: ids,
		until:   time.Now().Add(g.ttl()),
	}
	g.mu.Unlock()
	return user, ids, nil
}

func (g *GitHub) lookup(ctx context.Context, token string) (User, map[int64]struct{}, error) {
	user, err := g.fetchUser(ctx, token)
	if err != nil {
		return User{}, nil, err
	}
	ids, err := g.fetchRepoIDs(ctx, token)
	if err != nil {
		return User{}, nil, err
	}
	return user, ids, nil
}

// pruneLocked keeps the caches bounded. Caller holds g.mu.
func (g *GitHub) pruneLocked() {
	now := time.Now()
	if len(g.cache) >= maxCacheEntries {
		for k, e := range g.cache {
			if !now.Before(e.until) {
				delete(g.cache, k)
			}
		}
		if len(g.cache) >= maxCacheEntries {
			g.cache = make(map[string]cacheEntry)
		}
	}
	if g.reads == nil {
		g.reads = make(map[readKey]readEntry)
	}
	if len(g.reads) >= maxCacheEntries {
		for k, e := range g.reads {
			if !now.Before(e.until) {
				delete(g.reads, k)
			}
		}
		if len(g.reads) >= maxCacheEntries {
			g.reads = make(map[readKey]readEntry)
		}
	}
}

// CanReadIssues reports whether token can read repoID's issues, by asking
// GitHub for one issue with the caller's own token. Appearing in
// /user/repos is not enough: an organisation member's listing can include
// repositories the token's scope or an organisation policy hides. The answer
// is cached for the TTL, keyed by token hash and repository.
func (g *GitHub) CanReadIssues(ctx context.Context, token string, repoID int64) (bool, error) {
	if !ValidTokenShape(token) {
		return false, ErrBadToken
	}
	key := readKey{token: tokenKey(token), repo: repoID}
	g.mu.Lock()
	if g.reads == nil {
		g.reads = make(map[readKey]readEntry)
	}
	if e, ok := g.reads[key]; ok && time.Now().Before(e.until) {
		g.mu.Unlock()
		return e.ok, nil
	}
	g.mu.Unlock()

	release, err := g.acquire()
	if err != nil {
		return false, err
	}
	defer release()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repositories/%d/issues?per_page=1&state=all", g.base(), repoID), nil)
	if err != nil {
		return false, err
	}
	g.setHeaders(req, token)
	resp, err := g.client().Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	var ok bool
	switch {
	case resp.StatusCode == http.StatusOK:
		ok = true
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden,
		resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		ok = false
	default:
		return false, fmt.Errorf("github /repositories/%d/issues status %d", repoID, resp.StatusCode)
	}
	g.mu.Lock()
	g.pruneLocked()
	g.reads[key] = readEntry{ok: ok, until: time.Now().Add(g.ttl())}
	g.mu.Unlock()
	return ok, nil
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
	delete(g.cache, tokenKey(token))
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
		return User{}, errUnauthorized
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
			return nil, errUnauthorized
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

// BearerToken extracts the Authorization: Bearer value. (X-GitHub-Token is
// not accepted: nothing used it, and a second credential header doubles what
// proxies and logs must scrub.)
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) > len(p) && (h[:7] == "Bearer " || h[:7] == "bearer ") {
		return h[len(p):]
	}
	return ""
}
