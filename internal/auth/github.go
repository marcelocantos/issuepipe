// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package auth resolves GitHub user identity and repository access for
// Replica connections (🎯T32). No local ACLs: the Master mirrors GitHub's
// own permissions via the caller's user access token (PAT or App
// user-to-server token). Tokens are never persisted; caches and TrustFile
// hold only their SHA-256.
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

	"github.com/marcelocantos/issuepipe/internal/ratelog"
)

// User is the stable GitHub identity for a connecting Replica.
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// GitHub resolves identity and repo access from a user access token.
//
// A stranger can send any number of bearer tokens, and each uncached one
// costs calls to GitHub, so the lookup path is bounded: shape is checked
// before anything else; answers (failures too) are cached by token hash;
// concurrent lookups of one key share one call; a token has at most a few
// lookups in flight; all lookups share a few slots; and rejected tokens are
// budgeted per client address and overall. None of these may lock out the
// owner, so a token that has read a repository this Master tracks is
// trusted: it skips the budgets and the per-token limit, has slots of its
// own, and is remembered (by hash) across restarts in TrustFile.
type GitHub struct {
	// BaseURL defaults to https://api.github.com.
	BaseURL string
	// HTTP is optional; defaults to a client with a 10 s timeout.
	HTTP *http.Client
	// TTL for cached repo-access sets (default 60s).
	TTL time.Duration
	// LookupTimeout bounds one whole lookup (/user plus every page of
	// /user/repos, or one probe), however slow GitHub is. Default 30 s.
	LookupTimeout time.Duration
	// Tracked reports whether this Master holds repoID. A token that
	// CanReadIssues on a tracked repository becomes trusted. Nil: none is.
	Tracked func(repoID int64) bool
	// TrustFile, when set, keeps trusted token hashes across restarts, so
	// a deploy or restart does not leave the owner a stranger. Only SHA-256
	// hashes are written, never a token.
	TrustFile string

	mu    sync.Mutex
	cache map[string]cacheEntry
	// reads caches the per-repository issues probe (CanReadIssues), keyed
	// by token hash and repository id.
	reads map[readKey]readEntry
	// flights are the GitHub lookups running now, by cache key; perToken
	// counts them by token hash.
	flights  map[any]*flight
	perToken map[string]int
	// sharedInUse and reservedInUse count lookup slots in use.
	sharedInUse, reservedInUse int
	// failures counts GitHub 401s per client address, and overall, in the
	// current failureWindow.
	failures      map[string]*window
	failuresTotal window
	// trusted maps token hash to when it last read a tracked repository;
	// trustLoaded is whether TrustFile has been read.
	trusted     map[string]time.Time
	trustLoaded bool
	saveMu      sync.Mutex
}

// Limits on the lookup path.
const (
	// maxConcurrentLookups bounds simultaneous GitHub lookups for tokens
	// that are not trusted.
	maxConcurrentLookups = 8
	// maxReservedLookups are further slots only trusted tokens may use, so
	// strangers filling the shared ones cannot keep the owner on 503.
	maxReservedLookups = 4
	// maxLookupsPerToken bounds one untrusted token's lookups in flight, so
	// one valid GitHub account cannot hold every shared slot.
	maxLookupsPerToken = 2
	// defaultLookupTimeout is LookupTimeout's default.
	defaultLookupTimeout = 30 * time.Second
	// maxCacheEntries bounds each map; past it, expired entries are
	// dropped and, if that is not enough, the map is cleared.
	maxCacheEntries = 10000
	// staleGrace is how long past its TTL a remembered success may still be
	// served when no lookup slot is free or GitHub is failing.
	staleGrace = 5 * time.Minute
	// failureWindow, maxFailuresPerSource and maxFailuresPerWindow bound the
	// GitHub 401s tokens that are neither trusted nor recently accepted may
	// cause: per client address, and overall as a backstop so GitHub does
	// not throttle this Master's own address. Past either, such tokens get
	// ErrBusy without a call to GitHub.
	failureWindow        = time.Minute
	maxFailuresPerSource = 10
	maxFailuresPerWindow = 60
	// trustTTL is how long a trusted token stays trusted without reading a
	// tracked repository again; maxTrusted bounds the set.
	trustTTL   = 30 * 24 * time.Hour
	maxTrusted = 1000
	// trustSaveEvery is how stale a trusted token's last-seen time may get
	// in TrustFile before it is rewritten.
	trustSaveEvery = 24 * time.Hour
	// httpTimeout bounds each call to GitHub when no client is given.
	httpTimeout = 10 * time.Second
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

// ErrUnauthorized is GitHub rejecting the token.
var ErrUnauthorized = errors.New("github rejected the token (401)")

// ErrBadToken marks a bearer value that cannot be a GitHub token. No call
// to GitHub is made for it.
var ErrBadToken = errors.New("malformed token")

// ErrBusy means the lookup was refused to protect GitHub and this Master;
// the caller should retry shortly. The error returned wraps it and names
// the cause.
var ErrBusy = errors.New("auth busy")

var (
	errSlotsFull     = fmt.Errorf("%w: all %d GitHub lookup slots are in use", ErrBusy, maxConcurrentLookups)
	errTokenBusy     = fmt.Errorf("%w: this token already has %d GitHub lookups in flight", ErrBusy, maxLookupsPerToken)
	errSourceBudget  = fmt.Errorf("%w: more than %d rejected tokens from this address in the last minute", ErrBusy, maxFailuresPerSource)
	errOverallBudget = fmt.Errorf("%w: more than %d rejected tokens in the last minute", ErrBusy, maxFailuresPerWindow)
)

// saveLog limits repeated TrustFile write failures in the log.
var saveLog ratelog.RateLog

type cacheEntry struct {
	user    User
	repoIDs map[int64]struct{}
	err     error // set for a remembered failure
	until   time.Time
	// staleUntil is how long a success may still be served when a fresh
	// lookup is not possible. Zero for a failure.
	staleUntil time.Time
}

type readKey struct {
	token string // hash
	repo  int64
}

type readEntry struct {
	ok         bool
	err        error // a remembered transient failure
	until      time.Time
	staleUntil time.Time // as cacheEntry.staleUntil; zero unless ok
}

// flight is one GitHub lookup that callers wanting the same answer share.
type flight struct {
	done chan struct{}
	val  any
	err  error
}

type window struct {
	start time.Time
	count int
}

// full reports whether the window, reset if it has passed, has max
// failures already.
func (w *window) full(now time.Time, max int) bool {
	if now.Sub(w.start) >= failureWindow {
		w.start, w.count = now, 0
	}
	return w.count >= max
}

func (w *window) add(now time.Time) {
	w.full(now, 0)
	w.count++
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

// share runs lookup at most once at a time per key: a caller that arrives
// while it runs waits for the same answer instead of asking GitHub again.
// lookup runs detached from any one caller's context and is bounded by
// LookupTimeout instead, so a caller that gives up neither cancels the
// answer the others wait for nor leaves a cancellation cached; the answer
// still lands in the cache for the caller's retry. A new lookup needs a slot
// (trusted tokens may also use the reserved ones) and, for an untrusted
// token, room under maxLookupsPerToken.
func (g *GitHub) share(ctx context.Context, key any, tokenHash string, trusted bool, lookup func(context.Context) (any, error)) (any, error) {
	g.mu.Lock()
	f, ok := g.flights[key]
	if !ok {
		if !trusted && g.perToken[tokenHash] >= maxLookupsPerToken {
			g.mu.Unlock()
			return nil, errTokenBusy
		}
		reserved := false
		switch {
		case g.sharedInUse < maxConcurrentLookups:
			g.sharedInUse++
		case trusted && g.reservedInUse < maxReservedLookups:
			g.reservedInUse++
			reserved = true
		default:
			g.mu.Unlock()
			return nil, errSlotsFull
		}
		if g.flights == nil {
			g.flights = make(map[any]*flight)
			g.perToken = make(map[string]int)
		}
		f = &flight{done: make(chan struct{})}
		g.flights[key] = f
		g.perToken[tokenHash]++
		go func() {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.lookupTimeout())
			f.val, f.err = lookup(lctx)
			cancel()
			g.mu.Lock()
			if reserved {
				g.reservedInUse--
			} else {
				g.sharedInUse--
			}
			delete(g.flights, key)
			if g.perToken[tokenHash]--; g.perToken[tokenHash] <= 0 {
				delete(g.perToken, tokenHash)
			}
			g.mu.Unlock()
			close(f.done)
		}()
	}
	g.mu.Unlock()
	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// budgetLocked returns the error that refuses a lookup for a token that is
// neither trusted nor recently accepted, if source or everyone has used up
// the window's 401s. Caller holds g.mu.
func (g *GitHub) budgetLocked(source string, now time.Time) error {
	if g.failuresTotal.full(now, maxFailuresPerWindow) {
		return errOverallBudget
	}
	if w := g.failures[source]; w != nil && w.full(now, maxFailuresPerSource) {
		return errSourceBudget
	}
	return nil
}

// noteFailureLocked counts a GitHub 401 against source and the overall
// window. Caller holds g.mu.
func (g *GitHub) noteFailureLocked(source string, now time.Time) {
	g.failuresTotal.add(now)
	if g.failures == nil {
		g.failures = make(map[string]*window)
	}
	if len(g.failures) >= maxCacheEntries {
		for k, w := range g.failures {
			if now.Sub(w.start) >= failureWindow {
				delete(g.failures, k)
			}
		}
		if len(g.failures) >= maxCacheEntries {
			g.failures = make(map[string]*window)
		}
	}
	w := g.failures[source]
	if w == nil {
		w = &window{start: now}
		g.failures[source] = w
	}
	w.add(now)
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
	return defaultHTTP
}

// defaultHTTP has a timeout, unlike http.DefaultClient: a GitHub call that
// hangs would hold a lookup slot for ever.
var defaultHTTP = &http.Client{Timeout: httpTimeout}

func (g *GitHub) lookupTimeout() time.Duration {
	if g.LookupTimeout > 0 {
		return g.LookupTimeout
	}
	return defaultLookupTimeout
}

func (g *GitHub) ttl() time.Duration {
	if g.TTL > 0 {
		return g.TTL
	}
	return 60 * time.Second
}

// Resolve authenticates token and returns the user plus the set of
// repository numeric IDs the user can currently access (public + private
// via GET /user/repos). source is the client's address (ClientSource), which
// rejected tokens are budgeted by. Empty or malformed tokens fail with
// ErrBadToken without calling GitHub; answers are cached by token hash.
func (g *GitHub) Resolve(ctx context.Context, token, source string) (User, map[int64]struct{}, error) {
	if !ValidTokenShape(token) {
		return User{}, nil, ErrBadToken
	}
	key := tokenKey(token)
	now := time.Now()
	g.mu.Lock()
	if g.cache == nil {
		g.cache = make(map[string]cacheEntry)
	}
	prev, have := g.cache[key]
	if have && now.Before(prev.until) {
		g.mu.Unlock()
		return prev.result()
	}
	trusted := g.trustedLocked(key, now)
	recent := have && prev.err == nil && now.Before(prev.staleUntil)
	if !trusted && !recent {
		if err := g.budgetLocked(source, now); err != nil {
			g.mu.Unlock()
			return User{}, nil, err
		}
	}
	g.mu.Unlock()

	v, err := g.share(ctx, key, key, trusted, func(ctx context.Context) (any, error) {
		return g.resolveLookup(ctx, token, key, source)
	})
	if err != nil {
		if errors.Is(err, ErrBusy) && recent {
			// No slot: the token was good moments ago, so say so rather
			// than lock its owner out behind strangers' lookups.
			return prev.result()
		}
		return User{}, nil, err
	}
	return v.(cacheEntry).result()
}

// resolveLookup asks GitHub and records the answer. A 401 always wins: it
// replaces whatever was cached and ends the token's trust, and a transient
// failure never overwrites it with an older success.
func (g *GitHub) resolveLookup(ctx context.Context, token, key, source string) (any, error) {
	user, ids, err := g.lookup(ctx, token)
	g.mu.Lock()
	g.pruneLocked()
	now := time.Now()
	cur, have := g.cache[key]
	switch {
	case err == nil:
		e := cacheEntry{user: user, repoIDs: ids, until: now.Add(g.ttl()), staleUntil: now.Add(g.ttl() + staleGrace)}
		g.cache[key] = e
		g.mu.Unlock()
		return e, nil
	case errors.Is(err, ErrUnauthorized):
		g.noteFailureLocked(source, now)
		g.cache[key] = cacheEntry{err: ErrUnauthorized, until: now.Add(failureTTL)}
		wasTrusted := g.untrustLocked(key)
		g.mu.Unlock()
		if wasTrusted {
			g.saveTrust()
		}
		return nil, ErrUnauthorized
	case have && cur.err == nil && now.Before(cur.staleUntil):
		// GitHub failing, not rejecting: keep serving the remembered
		// success, and ask again in a few seconds.
		cur.until = now.Add(transientTTL)
		g.cache[key] = cur
		g.mu.Unlock()
		return cur, nil
	case have && errors.Is(cur.err, ErrUnauthorized) && now.Before(cur.until):
		g.mu.Unlock()
		return nil, ErrUnauthorized
	default:
		if !errors.Is(err, context.Canceled) {
			g.cache[key] = cacheEntry{err: err, until: now.Add(transientTTL)}
		}
		g.mu.Unlock()
		return nil, err
	}
}

// result is the entry's answer, with its own copy of the repository set.
func (e cacheEntry) result() (User, map[int64]struct{}, error) {
	if e.err != nil {
		return User{}, nil, e.err
	}
	ids := make(map[int64]struct{}, len(e.repoIDs))
	for id := range e.repoIDs {
		ids[id] = struct{}{}
	}
	return e.user, ids, nil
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
	if g.cache == nil {
		g.cache = make(map[string]cacheEntry)
	}
	if len(g.cache) >= maxCacheEntries {
		for k, e := range g.cache {
			if !now.Before(e.until) && !now.Before(e.staleUntil) {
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
			if !now.Before(e.until) && !now.Before(e.staleUntil) {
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
// is cached for the TTL, keyed by token hash and repository. A yes for a
// repository this Master tracks makes the token trusted.
func (g *GitHub) CanReadIssues(ctx context.Context, token string, repoID int64) (bool, error) {
	if !ValidTokenShape(token) {
		return false, ErrBadToken
	}
	tk := tokenKey(token)
	key := readKey{token: tk, repo: repoID}
	now := time.Now()
	g.mu.Lock()
	if g.reads == nil {
		g.reads = make(map[readKey]readEntry)
	}
	prev, have := g.reads[key]
	if have && now.Before(prev.until) {
		g.mu.Unlock()
		return prev.ok, prev.err
	}
	trusted := g.trustedLocked(tk, now)
	g.mu.Unlock()

	v, err := g.share(ctx, key, tk, trusted, func(ctx context.Context) (any, error) {
		return g.probe(ctx, token, key)
	})
	if err != nil {
		if errors.Is(err, ErrBusy) && have && prev.err == nil && now.Before(prev.staleUntil) {
			return prev.ok, nil
		}
		return false, err
	}
	return v.(bool), nil
}

// probe asks GitHub whether the token can read the repository's issues and
// records the answer.
func (g *GitHub) probe(ctx context.Context, token string, key readKey) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repositories/%d/issues?per_page=1&state=all", g.base(), key.repo), nil)
	if err != nil {
		return false, err
	}
	g.setHeaders(req, token)
	resp, err := g.client().Do(req)
	if err != nil {
		return g.readFailed(key, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	var ok bool
	switch {
	case resp.StatusCode == http.StatusOK:
		ok = true
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusForbidden && throttled(resp):
		// Rate limiting or abuse throttling says nothing about access.
		return g.readFailed(key, fmt.Errorf("github /repositories/%d/issues throttled (status %d)", key.repo, resp.StatusCode))
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden,
		resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		ok = false
	default:
		return g.readFailed(key, fmt.Errorf("github /repositories/%d/issues status %d", key.repo, resp.StatusCode))
	}
	tracked := ok && g.Tracked != nil && g.Tracked(key.repo)
	now := time.Now()
	e := readEntry{ok: ok, until: now.Add(g.ttl())}
	if ok {
		e.staleUntil = now.Add(g.ttl() + staleGrace)
	}
	g.mu.Lock()
	g.pruneLocked()
	g.reads[key] = e
	save := false
	switch {
	case tracked:
		save = g.trustLocked(key.token, now)
	case resp.StatusCode == http.StatusUnauthorized:
		g.untrustLocked(key.token)
		save = true
	}
	g.mu.Unlock()
	if save {
		g.saveTrust()
	}
	return ok, nil
}

// throttled reports whether a 403 from GitHub is a rate limit or abuse
// throttle rather than a refusal: primary limits exhaust X-RateLimit-Remaining,
// secondary ones send Retry-After.
func throttled(resp *http.Response) bool {
	return resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""
}

// readFailed handles a probe that could not decide: a remembered success
// keeps answering, anything else reports the error, remembered briefly so a
// throttled GitHub is not asked again by every request. A cancellation is
// never remembered: it says nothing about GitHub.
func (g *GitHub) readFailed(key readKey, err error) (any, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked()
	now := time.Now()
	if prev, have := g.reads[key]; have && prev.err == nil && now.Before(prev.staleUntil) {
		prev.until = now.Add(transientTTL)
		g.reads[key] = prev
		return prev.ok, nil
	}
	if !errors.Is(err, context.Canceled) {
		g.reads[key] = readEntry{err: err, until: now.Add(transientTTL)}
	}
	return false, err
}

// CanAccess reports whether token may read repoID.
func (g *GitHub) CanAccess(ctx context.Context, token, source string, repoID int64) (bool, User, error) {
	user, ids, err := g.Resolve(ctx, token, source)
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
		return User{}, ErrUnauthorized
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
			return nil, ErrUnauthorized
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
