// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build emulator

// Run with `make test-emulator`, which starts the Firestore emulator and
// sets FIRESTORE_EMULATOR_HOST.
package relay

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

type memLocal struct {
	mu      sync.Mutex
	applied []string
	seen    map[string]bool
	cursor  time.Time
}

func (m *memLocal) Seen(id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen[id], nil
}

func (m *memLocal) Apply(_ context.Context, d Delivery, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = map[string]bool{}
	}
	if string(body) != `{"n":"`+d.DeliveryID+`"}` {
		return fmt.Errorf("delivery %s body %q", d.DeliveryID, body)
	}
	m.seen[d.DeliveryID] = true
	m.applied = append(m.applied, d.DeliveryID)
	if d.ReceivedAt.After(m.cursor) {
		m.cursor = d.ReceivedAt
	}
	return nil
}

func (m *memLocal) Cursor() (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cursor, nil
}

func (m *memLocal) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.applied...)
}

func emulatorClient(t *testing.T) *firestore.Client {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Fatal("FIRESTORE_EMULATOR_HOST is not set; run make test-emulator")
	}
	// A fresh project per test isolates its documents in the emulator.
	project := fmt.Sprintf("issuepipe-test-%d", time.Now().UnixNano())
	client, err := firestore.NewClientWithDatabase(context.Background(), project, "issuepipe")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func put(t *testing.T, sink *FirestoreSink, id string) bool {
	t.Helper()
	gz, err := gzipBytes([]byte(`{"n":"` + id + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	created, err := sink.Create(context.Background(), Delivery{DeliveryID: id, Event: "issues", BodyGzip: gz,
		ExpireAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func waitFor(t *testing.T, local *memLocal, n int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for len(local.snapshot()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("applied %v, want %d", local.snapshot(), n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestListenerCatchesUpFollowsAndResumes(t *testing.T) {
	client := emulatorClient(t)
	sink := &FirestoreSink{Client: client}
	local := &memLocal{}

	// Backlog written before the laptop listens, larger than one page.
	for i := 0; i < 5; i++ {
		put(t, sink, fmt.Sprintf("backlog-%d", i))
	}
	if put(t, sink, "backlog-0") {
		t.Fatal("redelivery created a second document")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (&Listener{Client: client, Local: local, PageSize: 2}).Run(ctx) }()
	waitFor(t, local, 5)

	// Live: deliveries arriving while it listens.
	put(t, sink, "live-0")
	put(t, sink, "live-1")
	waitFor(t, local, 7)
	cancel()
	<-done

	// Offline: deliveries while nothing listens, then a restart resumes from
	// the cursor. The overlap window re-reads earlier documents, which Seen
	// must discard.
	put(t, sink, "offline-0")
	put(t, sink, "offline-1")
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- (&Listener{Client: client, Local: local, PageSize: 2}).Run(ctx) }()
	waitFor(t, local, 9)
	time.Sleep(500 * time.Millisecond) // a duplicate would arrive now
	got := local.snapshot()
	want := []string{"backlog-0", "backlog-1", "backlog-2", "backlog-3", "backlog-4", "live-0", "live-1", "offline-0", "offline-1"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("applied %v\nwant    %v", got, want)
	}
}
