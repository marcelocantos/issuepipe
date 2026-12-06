// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"fmt"
	"log"
	"sort"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FirestoreSink stores deliveries as documents named by delivery id.
type FirestoreSink struct {
	Client *firestore.Client
}

// Create implements Sink.
func (s *FirestoreSink) Create(ctx context.Context, d Delivery) (bool, error) {
	_, err := s.Client.Collection(Collection).Doc(d.DeliveryID).Create(ctx, d)
	if status.Code(err) == codes.AlreadyExists {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Local is the laptop side of the relay: a durable log of deliveries
// already handled.
type Local interface {
	// Seen reports whether a delivery is already in the local log.
	Seen(deliveryID string) (bool, error)
	// Apply handles a delivery and records it in the log, with its
	// received_at as the new cursor, so a delivery is logged exactly once.
	// It must be safe to repeat for a delivery not yet logged.
	Apply(ctx context.Context, d Delivery, body []byte) error
	// Cursor is the latest received_at in the log; zero when empty.
	Cursor() (time.Time, error)
}

// Listener replays every delivery after the local cursor, then follows new
// ones as Firestore pushes them. It reconnects with backoff on any error, so
// it survives the laptop losing its network for any length of time.
type Listener struct {
	Client *firestore.Client
	Local  Local
	// Overlap re-reads deliveries this far before the cursor on every
	// (re)connect, so a delivery committed just before the cursor's
	// timestamp is not skipped; Seen discards the repeats. Default 5m.
	Overlap time.Duration
	// PageSize bounds each catch-up read. Default 200.
	PageSize int
}

const (
	defaultOverlap  = 5 * time.Minute
	defaultPageSize = 200
	minBackoff      = time.Second
	maxBackoff      = time.Minute
)

// Run blocks until ctx is done.
func (l *Listener) Run(ctx context.Context) error {
	backoff := minBackoff
	for {
		started := time.Now()
		err := l.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("relay: listener stopped: %v", err)
		if time.Since(started) > maxBackoff {
			backoff = minBackoff
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// session catches up from the cursor in pages, then listens.
func (l *Listener) session(ctx context.Context) error {
	overlap := l.Overlap
	if overlap <= 0 {
		overlap = defaultOverlap
	}
	pageSize := l.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	cursor, err := l.Local.Cursor()
	if err != nil {
		return fmt.Errorf("read cursor: %w", err)
	}
	coll := l.Client.Collection(Collection)
	base := coll.OrderBy("received_at", firestore.Asc).OrderBy(firestore.DocumentID, firestore.Asc)
	from := base
	if !cursor.IsZero() {
		from = coll.Where("received_at", ">=", cursor.Add(-overlap)).
			OrderBy("received_at", firestore.Asc).OrderBy(firestore.DocumentID, firestore.Asc)
	}

	// Catch up. lastAt/lastID track the newest document read so far.
	var lastAt time.Time
	var lastID string
	applied := 0
	for {
		q := from
		if lastID != "" {
			q = base.StartAfter(lastAt, lastID)
		}
		docs, err := q.Limit(pageSize).Documents(ctx).GetAll()
		if err != nil {
			return fmt.Errorf("catch up: %w", err)
		}
		for _, doc := range docs {
			n, err := l.handle(ctx, doc)
			if err != nil {
				return err
			}
			applied += n
			lastAt, lastID = doc.Data()["received_at"].(time.Time), doc.Ref.ID
		}
		if len(docs) < pageSize {
			break
		}
	}
	log.Printf("relay: caught up (%d new deliveries); listening", applied)

	follow := from
	if lastID != "" {
		follow = base.StartAfter(lastAt, lastID)
	}
	it := follow.Snapshots(ctx)
	defer it.Stop()
	for {
		snap, err := it.Next()
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		var added []*firestore.DocumentSnapshot
		for _, ch := range snap.Changes {
			if ch.Kind == firestore.DocumentAdded {
				added = append(added, ch.Doc)
			}
		}
		sort.Slice(added, func(i, j int) bool {
			ai, aj := added[i].Data()["received_at"].(time.Time), added[j].Data()["received_at"].(time.Time)
			if !ai.Equal(aj) {
				return ai.Before(aj)
			}
			return added[i].Ref.ID < added[j].Ref.ID
		})
		for _, doc := range added {
			if _, err := l.handle(ctx, doc); err != nil {
				return err
			}
		}
	}
}

// handle applies one document unless it is already logged; it reports 1
// when it applied it.
func (l *Listener) handle(ctx context.Context, doc *firestore.DocumentSnapshot) (int, error) {
	seen, err := l.Local.Seen(doc.Ref.ID)
	if err != nil {
		return 0, fmt.Errorf("check delivery %s: %w", doc.Ref.ID, err)
	}
	if seen {
		return 0, nil
	}
	var d Delivery
	if err := doc.DataTo(&d); err != nil {
		return 0, fmt.Errorf("decode delivery %s: %w", doc.Ref.ID, err)
	}
	d.DeliveryID = doc.Ref.ID
	body, err := d.Body()
	if err != nil {
		return 0, err
	}
	if err := l.Local.Apply(ctx, d, body); err != nil {
		return 0, fmt.Errorf("apply delivery %s: %w", doc.Ref.ID, err)
	}
	return 1, nil
}
