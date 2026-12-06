// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package connect

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// RepoSet is the daemon's readable repositories: those configured at start
// plus those connected since, persisted to a JSON file so a connect
// survives restarts.
type RepoSet struct {
	path string

	mu    sync.Mutex
	repos map[int64]string // id -> owner/name ("" when configured by id only)
}

type repoFile struct {
	Repos []repoEntry `json:"repos"`
}

type repoEntry struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
}

// OpenRepoSet loads path (absent means empty) and adds ids configured
// elsewhere. Configured ids are written to the file with the next Add, so
// the file is the complete set.
func OpenRepoSet(path string, configured map[int64]struct{}) (*RepoSet, error) {
	s := &RepoSet{path: path, repos: map[int64]string{}}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var f repoFile
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, r := range f.Repos {
			if r.ID > 0 {
				s.repos[r.ID] = r.Name
			}
		}
	}
	for id := range configured {
		if _, ok := s.repos[id]; !ok {
			s.repos[id] = ""
		}
	}
	return s, nil
}

// Snapshot returns the readable ids.
func (s *RepoSet) Snapshot() map[int64]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int64]struct{}, len(s.repos))
	for id := range s.repos {
		out[id] = struct{}{}
	}
	return out
}

// Add records a connected repository and persists the set atomically.
func (s *RepoSet) Add(id int64, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.repos[id]; ok && cur == name {
		return nil
	}
	s.repos[id] = name
	var f repoFile
	for rid, n := range s.repos {
		f.Repos = append(f.Repos, repoEntry{ID: rid, Name: n})
	}
	sort.Slice(f.Repos, func(i, j int) bool { return f.Repos[i].ID < f.Repos[j].ID })
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".repos-*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
