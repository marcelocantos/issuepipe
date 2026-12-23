// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// trustFile is TrustFile's format: token SHA-256 (hex) to when the token
// last read a repository this Master tracks.
type trustFile struct {
	Version int                  `json:"version"`
	Tokens  map[string]time.Time `json:"tokens"`
}

// trustedLocked reports whether the token hashed tk is trusted. The first
// call reads TrustFile. Caller holds g.mu.
func (g *GitHub) trustedLocked(tk string, now time.Time) bool {
	g.loadTrustLocked()
	seen, ok := g.trusted[tk]
	return ok && now.Sub(seen) < trustTTL
}

// trustLocked records that tk read a tracked repository now, and reports
// whether TrustFile should be rewritten: a new token, or a last-seen time
// older than trustSaveEvery. Caller holds g.mu.
func (g *GitHub) trustLocked(tk string, now time.Time) bool {
	g.loadTrustLocked()
	seen, ok := g.trusted[tk]
	if ok && now.Sub(seen) < trustSaveEvery {
		return false
	}
	g.trusted[tk] = now
	if len(g.trusted) > maxTrusted {
		g.trimTrustLocked(now)
	}
	return true
}

// untrustLocked forgets tk (GitHub rejected it) and reports whether it had
// been trusted. Caller holds g.mu.
func (g *GitHub) untrustLocked(tk string) bool {
	g.loadTrustLocked()
	if _, ok := g.trusted[tk]; !ok {
		return false
	}
	delete(g.trusted, tk)
	return true
}

// trimTrustLocked drops expired entries and then the least recently seen
// until the set fits maxTrusted. Caller holds g.mu.
func (g *GitHub) trimTrustLocked(now time.Time) {
	for k, seen := range g.trusted {
		if now.Sub(seen) >= trustTTL {
			delete(g.trusted, k)
		}
	}
	if len(g.trusted) <= maxTrusted {
		return
	}
	keys := make([]string, 0, len(g.trusted))
	for k := range g.trusted {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return g.trusted[keys[i]].Before(g.trusted[keys[j]]) })
	for _, k := range keys[:len(keys)-maxTrusted] {
		delete(g.trusted, k)
	}
}

// loadTrustLocked reads TrustFile once. A missing file is an empty set; an
// unreadable one is logged and treated as empty (everyone a stranger, as
// before trust was remembered). Caller holds g.mu.
func (g *GitHub) loadTrustLocked() {
	if g.trustLoaded {
		return
	}
	g.trustLoaded = true
	g.trusted = make(map[string]time.Time)
	if g.TrustFile == "" {
		return
	}
	raw, err := os.ReadFile(g.TrustFile)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var f trustFile
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err != nil {
		log.Printf("auth: trusted tokens not loaded, every token starts as a stranger: %v", err)
		return
	}
	now := time.Now()
	for k, seen := range f.Tokens {
		if len(k) == 2*32 && now.Sub(seen) < trustTTL {
			g.trusted[k] = seen
		}
	}
	if len(g.trusted) > maxTrusted {
		g.trimTrustLocked(now)
	}
}

// saveTrust writes the trusted set to TrustFile (atomically, owner-only).
// Writes are serialised and each takes its snapshot after the change that
// asked for it, so the last write holds the latest set.
func (g *GitHub) saveTrust() {
	if g.TrustFile == "" {
		return
	}
	g.saveMu.Lock()
	defer g.saveMu.Unlock()
	g.mu.Lock()
	f := trustFile{Version: 1, Tokens: make(map[string]time.Time, len(g.trusted))}
	for k, v := range g.trusted {
		f.Tokens[k] = v
	}
	g.mu.Unlock()
	if err := writeFileAtomic(g.TrustFile, f); err != nil {
		saveLog.Printf("auth: trusted tokens not saved; a restart will forget them: %v", err)
	}
}

func writeFileAtomic(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
