// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package tesla receives a car's Fleet Telemetry stream and keeps the
// latest value of each field as shared state: one sqlpipe Master (car.db)
// that a single authenticated Replica (the owner's Mac) follows over
// POST /v1/pipe/car. Nothing here is a queue: a row is the car's current
// fact, keyed by vehicle and field, rewritten only when the value changes.
package tesla

import (
	"fmt"
	"path/filepath"
	"sync"
	"unicode/utf8"

	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
)

// schema is car.db. Each table has one writer (this process). Keys follow
// Jevons's fact model: a writer-assigned rowid with the natural key UNIQUE
// beside it, and an identity never moves to another row.
const schema = `
CREATE TABLE vehicle (
  pk INTEGER PRIMARY KEY,
  vin TEXT NOT NULL UNIQUE,
  -- 1 while the car holds a telemetry connection open.
  connected INTEGER NOT NULL,
  -- When the car last connected or disconnected (unix ms).
  connected_changed_at INTEGER NOT NULL,
  -- When a record from the car last arrived (unix ms).
  seen_at INTEGER NOT NULL
);

CREATE TABLE signal (
  pk INTEGER PRIMARY KEY,
  vin TEXT NOT NULL,
  -- Tesla's field name (vehicle_data.proto Field), e.g. MinutesToArrival.
  field TEXT NOT NULL,
  -- The value's kind: string, int, float, bool, location, enum or invalid.
  -- invalid is the car saying the field has no value now (for example, no
  -- destination set), which is a fact, not an absence of one.
  kind TEXT NOT NULL,
  -- Text form: numbers in Go's shortest form, enums by name, a location
  -- as "lat,lon", invalid as ''.
  value TEXT NOT NULL,
  -- The car's own timestamp for the record that set this value (unix ms).
  created_at INTEGER NOT NULL,
  UNIQUE (vin, field)
);
`

// Store is the car.db Master. Every use goes through mu: the database
// handle is not safe for concurrent use.
type Store struct {
	mu      sync.Mutex
	db      *sqlpipe.Database
	master  *sqlpipe.Master
	changed chan struct{} // closed and replaced on every committed change
}

// OpenStore opens (or creates) dir/car.db as a sqlpipe Master.
func OpenStore(dir string) (*Store, error) {
	db, err := sqlpipe.OpenDatabase(filepath.Join(dir, "car.db"))
	if err != nil {
		return nil, fmt.Errorf("open car.db: %w", err)
	}
	if err := db.Exec("PRAGMA busy_timeout = 1000"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := db.Migrate(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate car.db: %w", err)
	}
	master, err := sqlpipe.NewMaster(db, sqlpipe.MasterConfig{})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{db: db, master: master, changed: make(chan struct{})}
	// A restart loses any open connection; the car reconnects and says so.
	if err := s.tx(func(tx *sqlpipe.Tx) error {
		return tx.Exec("UPDATE vehicle SET connected = 0 WHERE connected = 1")
	}); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// Close releases the Master and the database.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.master.Close()
	return s.db.Close()
}

// Signal is one field's value from one record.
type Signal struct {
	Field string
	Kind  string
	Value string
}

// tx runs fn in a transaction and wakes waiting pipe readers.
func (s *Store) tx(fn func(*sqlpipe.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.db.Tx(fn); err != nil {
		return err
	}
	close(s.changed)
	s.changed = make(chan struct{})
	return nil
}

// Connected records that a car opened (true) or closed its stream.
func (s *Store) Connected(vin string, on bool, at int64) error {
	flag := 0
	if on {
		flag = 1
	}
	return s.tx(func(tx *sqlpipe.Tx) error {
		return tx.Exec(`INSERT INTO vehicle (vin, connected, connected_changed_at, seen_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(vin) DO UPDATE SET connected = excluded.connected, connected_changed_at = excluded.connected_changed_at
			WHERE connected IS NOT excluded.connected`, vin, flag, at, at)
	})
}

const (
	// maxFieldLen and maxValueLen bound a row's text. The longest real
	// value is a destination's name.
	maxFieldLen = 64
	maxValueLen = 1024
)

var knownKinds = map[string]bool{"string": true, "int": true, "float": true, "bool": true, "location": true, "enum": true, "invalid": true}

// storable is whether a signal may become a row: a plain field name, a
// known kind and a value within bounds. Signals reach Record from a car's
// own record, which is input, not a promise.
func storable(sig Signal) bool {
	if sig.Field == "" || len(sig.Field) > maxFieldLen || !knownKinds[sig.Kind] || len(sig.Value) > maxValueLen {
		return false
	}
	for _, r := range sig.Field {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return utf8.ValidString(sig.Value)
}

// Record writes one telemetry record's values. A value equal to the one
// held is not rewritten, so a car that resends the same state makes no
// change for the replica to carry. seen_at moves at most once a minute
// for the same reason. A record can only come from an open connection, so
// it also marks the car connected: with overlapping connections, one
// closing must not leave a car that is still talking shown as gone.
func (s *Store) Record(vin string, createdAt, receivedAt int64, signals []Signal) error {
	return s.tx(func(tx *sqlpipe.Tx) error {
		if err := tx.Exec(`INSERT INTO vehicle (vin, connected, connected_changed_at, seen_at) VALUES (?, 1, ?, ?)
			ON CONFLICT(vin) DO UPDATE SET
			  seen_at = CASE WHEN excluded.seen_at - seen_at >= 60000 THEN excluded.seen_at ELSE seen_at END,
			  connected = 1,
			  connected_changed_at = CASE WHEN connected = 0 THEN excluded.seen_at ELSE connected_changed_at END
			WHERE connected = 0 OR excluded.seen_at - seen_at >= 60000`, vin, receivedAt, receivedAt); err != nil {
			return err
		}
		for _, sig := range signals {
			if !storable(sig) {
				continue
			}
			if err := tx.Exec(`INSERT INTO signal (vin, field, kind, value, created_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(vin, field) DO UPDATE SET kind = excluded.kind, value = excluded.value, created_at = excluded.created_at
				WHERE (kind, value) IS NOT (excluded.kind, excluded.value) AND excluded.created_at >= created_at`,
				vin, sig.Field, sig.Kind, sig.Value, createdAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// Signals returns the held values for a car, by field. For tests and
// diagnostics.
func (s *Store) Signals(vin string) (map[string]Signal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Query("SELECT field, kind, value FROM signal WHERE vin = ?", vin)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Signal, len(res.Rows))
	for _, row := range res.Rows {
		f, _ := row[0].(string)
		k, _ := row[1].(string)
		v, _ := row[2].(string)
		out[f] = Signal{Field: f, Kind: k, Value: v}
	}
	return out, nil
}

// Connected reports whether the car is marked as holding a connection. For
// tests and diagnostics.
func (s *Store) IsConnected(vin string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Query("SELECT connected FROM vehicle WHERE vin = ?", vin)
	if err != nil || len(res.Rows) == 0 {
		return false, err
	}
	n, _ := res.Rows[0][0].(int64)
	return n != 0, nil
}
