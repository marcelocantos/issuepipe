// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
)

// Catalog holds one sqlpipe Master database per GitHub repository id.
// Per-repo partitioning is required so authorization (T32) can gate
// convergence at table/DB ownership granularity without leaking
// existence of unauthorized rows via bucket-hash diffs.
type Catalog struct {
	mu   sync.Mutex
	root string
	// repos maps GitHub repository numeric id → open store.
	repos map[int64]*RepoDB
	// closed is set by Close; Get then refuses to open databases, so work
	// still running at shutdown (boot backfill, a late handler) cannot
	// reopen files behind the closed catalog.
	closed bool
	// waiters holds, per repository, a channel closed at its next change.
	waiters map[int64]chan struct{}
}

// RepoDB is one repository's SQLite file plus its sqlpipe Master.
type RepoDB struct {
	// mu serializes every use of DB and Master. sqlpipe handles are not
	// safe for concurrent use: two overlapping deliveries for one
	// repository crashed the process in Master.Flush (sync analysis D1).
	// Code outside this package must not touch DB or Master while the
	// server is running; tests may.
	mu sync.Mutex
	// onChange is called after a write that changed exported content.
	onChange func()
	RepoID   int64
	Path     string
	DB       *sqlpipe.Database
	Master   *sqlpipe.Master
}

// OpenCatalog creates or opens a catalog rooted at dir.
func OpenCatalog(dir string) (*Catalog, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	return &Catalog{
		root:    dir,
		repos:   make(map[int64]*RepoDB),
		waiters: make(map[int64]chan struct{}),
	}, nil
}

// Close closes every open repo database.
func (c *Catalog) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	var first error
	for id, r := range c.repos {
		if err := r.close(); err != nil && first == nil {
			first = err
		}
		delete(c.repos, id)
	}
	return first
}

// Get returns the open RepoDB for repoID, opening it on first use.
func (c *Catalog) Get(repoID int64) (*RepoDB, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	if r, ok := c.repos[repoID]; ok {
		return r, nil
	}
	path := filepath.Join(c.root, fmt.Sprintf("repo_%d.db", repoID))
	// Open without schemaDDL: sqlift migrate would treat sqlpipe meta
	// tables as "undesired" on subsequent opens.
	db, err := sqlpipe.OpenDatabase(path)
	if err != nil {
		return nil, fmt.Errorf("open repo %d db: %w", repoID, err)
	}
	if err := ensureSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ensure schema for repo %d: %w", repoID, err)
	}
	master, err := sqlpipe.NewMaster(db, sqlpipe.MasterConfig{})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("new master for repo %d: %w", repoID, err)
	}
	r := &RepoDB{RepoID: repoID, Path: path, DB: db, Master: master,
		onChange: func() { c.notify(repoID) }}
	c.repos[repoID] = r
	return r, nil
}

// ErrClosed reports use of a repository, or of the catalog, after the
// catalog was closed.
var ErrClosed = errors.New("repo database closed")

// ErrNoRepo reports that no database exists on disk for a repository.
var ErrNoRepo = errors.New("no database for repo")

// Lookup returns the RepoDB for repoID only if its database already exists,
// and ErrNoRepo otherwise. Readers use it so that reading an export never
// creates a database (sync analysis D8).
func (c *Catalog) Lookup(repoID int64) (*RepoDB, error) {
	c.mu.Lock()
	r, ok := c.repos[repoID]
	c.mu.Unlock()
	if ok {
		return r, nil
	}
	path := filepath.Join(c.root, fmt.Sprintf("repo_%d.db", repoID))
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNoRepo
		}
		return nil, err
	}
	return c.Get(repoID)
}

// Has reports whether the catalog holds repoID (open, or a database on
// disk), without opening anything.
func (c *Catalog) Has(repoID int64) bool {
	c.mu.Lock()
	_, ok := c.repos[repoID]
	c.mu.Unlock()
	if ok {
		return true
	}
	_, err := os.Stat(filepath.Join(c.root, fmt.Sprintf("repo_%d.db", repoID)))
	return err == nil
}

// ensureSchema creates the tables a repository database needs and adds
// columns introduced after a table first shipped. It runs before the Master
// is created, so the Master sees the final schema.
func ensureSchema(db *sqlpipe.Database) error {
	if err := db.Exec(IssuesDDL); err != nil {
		return fmt.Errorf("issues table: %w", err)
	}
	if err := db.Exec(CommentsDDL); err != nil {
		return fmt.Errorf("comments table: %w", err)
	}
	for _, col := range columnsAdded {
		res, err := db.Query(`SELECT 1 FROM pragma_table_info(?) WHERE name = ?`, col.Table, col.Name)
		if err != nil {
			return fmt.Errorf("read %s columns: %w", col.Table, err)
		}
		if len(res.Rows) > 0 {
			continue
		}
		if err := db.Exec(col.DDL); err != nil {
			return fmt.Errorf("add %s.%s: %w", col.Table, col.Name, err)
		}
	}
	if err := db.Exec(MetaDDL); err != nil {
		return fmt.Errorf("repo_meta table: %w", err)
	}
	return nil
}

// Changed returns a channel that is closed the next time exported content
// in the repository changes. Take it before reading the revision, so a
// change between the read and the wait is not missed.
func (c *Catalog) Changed(repoID int64) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.waiters[repoID]
	if !ok {
		ch = make(chan struct{})
		c.waiters[repoID] = ch
	}
	return ch
}

func (c *Catalog) notify(repoID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.waiters[repoID]; ok {
		close(ch)
		delete(c.waiters, repoID)
	}
}

// ListOpen returns a snapshot of currently open repo IDs.
func (c *Catalog) ListOpen() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]int64, 0, len(c.repos))
	for id := range c.repos {
		out = append(out, id)
	}
	return out
}

// DiscoverRepoIDs lists on-disk repo_*.db files under the catalog root
// (used by cold-start backfill when the process restarts with an empty
// in-memory map but a surviving volume).
func (c *Catalog) DiscoverRepoIDs() ([]int64, error) {
	entries, err := os.ReadDir(c.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ids []int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		var id int64
		// Sscanf accepts a prefix, so repo_42.db-wal and repo_42.db.bak
		// scan as 42. Only the canonical file is a catalog.
		if _, err := fmt.Sscanf(e.Name(), "repo_%d.db", &id); err != nil {
			continue
		}
		if e.Name() != fmt.Sprintf("repo_%d.db", id) {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (r *RepoDB) close() error {
	// Wait for any write in progress; later calls see the nil handles and
	// return ErrClosed instead of touching freed cgo state.
	r.mu.Lock()
	defer r.mu.Unlock()
	var first error
	if r.Master != nil {
		if err := r.Master.Close(); err != nil && first == nil {
			first = err
		}
		r.Master = nil
	}
	if r.DB != nil {
		if err := r.DB.Close(); err != nil && first == nil {
			first = err
		}
		r.DB = nil
	}
	return first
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
