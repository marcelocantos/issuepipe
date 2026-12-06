// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"sync"
	"time"

	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
)

// EventLogDDL is the laptop's raw log of every GitHub delivery the relay
// brought down, whatever its event type. received_ns (Unix nanoseconds of
// the cloud ingest's commit) orders the log and is the relay cursor.
const EventLogDDL = `
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY,
  delivery_id TEXT NOT NULL UNIQUE,
  event TEXT NOT NULL,
  action TEXT NOT NULL DEFAULT '',
  repo_id INTEGER NOT NULL DEFAULT 0,
  repo TEXT NOT NULL DEFAULT '',
  received_ns INTEGER NOT NULL,
  logged_ns INTEGER NOT NULL,
  body_gz BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS events_received ON events(received_ns);
CREATE INDEX IF NOT EXISTS events_repo ON events(repo_id, received_ns);
`

// EventLog is the local copy of the GitHub firehose. It is a plain SQLite
// file with no sqlpipe Master: nothing replicates it.
type EventLog struct {
	mu sync.Mutex
	db *sqlpipe.Database
}

// LoggedEvent is one row of the event log.
type LoggedEvent struct {
	DeliveryID string
	Event      string
	Action     string
	RepoID     int64
	Repo       string
	ReceivedAt time.Time
	BodyGzip   []byte
}

// OpenEventLog opens or creates the log at path.
func OpenEventLog(path string) (*EventLog, error) {
	db, err := sqlpipe.OpenDatabase(path)
	if err != nil {
		return nil, fmt.Errorf("open event log: %w", err)
	}
	if err := db.Exec(EventLogDDL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("event log schema: %w", err)
	}
	return &EventLog{db: db}, nil
}

// Close closes the log.
func (l *EventLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.db == nil {
		return nil
	}
	err := l.db.Close()
	l.db = nil
	return err
}

// Seen reports whether a delivery is logged.
func (l *EventLog) Seen(deliveryID string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.db == nil {
		return false, ErrClosed
	}
	res, err := l.db.Query(`SELECT 1 FROM events WHERE delivery_id = ?`, deliveryID)
	if err != nil {
		return false, err
	}
	return len(res.Rows) > 0, nil
}

// Record logs a delivery. Recording one already logged is a no-op.
func (l *EventLog) Record(e LoggedEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.db == nil {
		return ErrClosed
	}
	return l.db.Exec(`
INSERT OR IGNORE INTO events (delivery_id, event, action, repo_id, repo, received_ns, logged_ns, body_gz)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.DeliveryID, e.Event, e.Action, e.RepoID, e.Repo,
		e.ReceivedAt.UnixNano(), time.Now().UnixNano(), e.BodyGzip)
}

// Cursor returns the latest received_at in the log, or the zero time.
func (l *EventLog) Cursor() (time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.db == nil {
		return time.Time{}, ErrClosed
	}
	res, err := l.db.Query(`SELECT COALESCE(MAX(received_ns), 0) FROM events`)
	if err != nil {
		return time.Time{}, err
	}
	ns := asInt64(res.Rows[0][0])
	if ns == 0 {
		return time.Time{}, nil
	}
	return time.Unix(0, ns).UTC(), nil
}

// Count returns the number of logged deliveries.
func (l *EventLog) Count() (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.db == nil {
		return 0, ErrClosed
	}
	res, err := l.db.Query(`SELECT COUNT(*) FROM events`)
	if err != nil {
		return 0, err
	}
	return asInt64(res.Rows[0][0]), nil
}
