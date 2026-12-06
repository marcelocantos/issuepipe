// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const ingest = "https://ingest.example/"

type hook struct {
	ID     int64          `json:"id"`
	Events []string       `json:"events"`
	Active bool           `json:"active"`
	Config map[string]any `json:"config"`
}

// fakeGitHub serves one repository's lookup and hooks API.
type fakeGitHub struct {
	mu     sync.Mutex
	admin  bool
	hooks  []hook
	nextID int64
	calls  []string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer gh-token" {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widget":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "full_name": "acme/widget", "permissions": map[string]any{"admin": f.admin}})
	case !f.admin && strings.HasPrefix(r.URL.Path, "/repos/acme/widget/hooks"):
		http.Error(w, "not found", http.StatusNotFound)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widget/hooks":
		_ = json.NewEncoder(w).Encode(f.hooks)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widget/hooks":
		var h hook
		_ = json.NewDecoder(r.Body).Decode(&h)
		f.nextID++
		h.ID = f.nextID
		f.hooks = append(f.hooks, h)
		_ = json.NewEncoder(w).Encode(h)
	case strings.HasPrefix(r.URL.Path, "/repos/acme/widget/hooks/"):
		var id int64
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/repos/acme/widget/hooks/"), "%d", &id)
		for i, h := range f.hooks {
			if h.ID != id {
				continue
			}
			if r.Method == http.MethodDelete {
				f.hooks = append(f.hooks[:i], f.hooks[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var upd hook
			_ = json.NewDecoder(r.Body).Decode(&upd)
			upd.ID = id
			f.hooks[i] = upd
			_ = json.NewEncoder(w).Encode(upd)
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGitHub) mutations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

func newLinker(t *testing.T, gh *fakeGitHub) (*Linker, *int) {
	t.Helper()
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	repos, err := OpenRepoSet(filepath.Join(t.TempDir(), "repos.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	backfills := 0
	return &Linker{
		GitHub:    &GitHub{BaseURL: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "gh-token", nil }},
		IngestURL: ingest,
		Secret:    func(context.Context) (string, error) { return "hook-secret", nil },
		Repos:     repos,
		Backfill:  func(context.Context, int64) error { backfills++; return nil },
		Revision:  func(int64) (int64, error) { return 7, nil },
	}, &backfills
}

func TestConnectCreatesOneHookAndIsIdempotent(t *testing.T) {
	gh := &fakeGitHub{admin: true}
	l, backfills := newLinker(t, gh)
	res, err := l.Connect(context.Background(), "acme/widget")
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{RepoID: 42, Repo: "acme/widget", Revision: 7, Hook: "created"}) || *backfills != 1 {
		t.Fatalf("first connect %+v, backfills %d", res, *backfills)
	}
	if len(gh.hooks) != 1 {
		t.Fatalf("hooks %+v", gh.hooks)
	}
	h := gh.hooks[0]
	if !h.Active || fmt.Sprint(h.Events) != "[*]" || h.Config["url"] != ingest || h.Config["secret"] != "hook-secret" || h.Config["content_type"] != "json" {
		t.Fatalf("hook %+v", h)
	}
	if _, ok := l.Repos.Snapshot()[42]; !ok {
		t.Fatal("repo not readable after connect")
	}

	res, err = l.Connect(context.Background(), "acme/widget")
	if err != nil {
		t.Fatal(err)
	}
	if res.Hook != "updated" || res.DuplicatesRemoved != 0 || len(gh.hooks) != 1 {
		t.Fatalf("second connect %+v, hooks %d", res, len(gh.hooks))
	}
	// Persisted: a fresh set from the same file still has it.
	again, err := OpenRepoSet(l.Repos.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := again.Snapshot()[42]; !ok {
		t.Fatal("connect not persisted")
	}
}

func TestConnectRepointsLegacyAndRemovesDuplicates(t *testing.T) {
	gh := &fakeGitHub{admin: true, nextID: 10, hooks: []hook{
		{ID: 1, Active: true, Events: []string{"issues"}, Config: map[string]any{"url": LegacyHookURLs[0]}},
		{ID: 2, Active: true, Events: []string{"*"}, Config: map[string]any{"url": ingest}},
		{ID: 3, Active: true, Events: []string{"push"}, Config: map[string]any{"url": "https://ci.example/hook"}},
	}}
	l, _ := newLinker(t, gh)
	res, err := l.Connect(context.Background(), "acme/widget")
	if err != nil {
		t.Fatal(err)
	}
	if res.Hook != "updated" || res.DuplicatesRemoved != 1 {
		t.Fatalf("result %+v", res)
	}
	if len(gh.hooks) != 2 || gh.hooks[0].ID != 1 || gh.hooks[0].Config["url"] != ingest || fmt.Sprint(gh.hooks[0].Events) != "[*]" ||
		gh.hooks[1].ID != 3 || gh.hooks[1].Config["url"] != "https://ci.example/hook" {
		t.Fatalf("hooks after connect %+v", gh.hooks)
	}
}

func TestConnectRefusesWithoutAdminAndChangesNothing(t *testing.T) {
	gh := &fakeGitHub{admin: false}
	l, backfills := newLinker(t, gh)
	_, err := l.Connect(context.Background(), "acme/widget")
	if !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("err %v, want ErrNotAdmin", err)
	}
	if m := gh.mutations(); len(m) != 0 || *backfills != 0 || len(l.Repos.Snapshot()) != 0 {
		t.Fatalf("mutations %v backfills %d repos %v", m, *backfills, l.Repos.Snapshot())
	}
	if _, err := l.Connect(context.Background(), "acme/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing repo: %v", err)
	}
	if _, err := l.Connect(context.Background(), "../etc"); !errors.Is(err, ErrBadRepo) {
		t.Fatalf("bad name: %v", err)
	}
}
