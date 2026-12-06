// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/relay"
	"github.com/marcelocantos/issuepipe/internal/store"
)

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestLocalSinkLogsEveryEventAndAppliesIssues(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(filepath.Join(dir, "repos"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	events, err := store.OpenEventLog(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	s := &localSink{cat: cat, events: events}

	issue := `{"action":"opened","issue":{"node_id":"I_1","number":1,"title":"pilot","state":"open","updated_at":"2026-12-06T00:00:00Z","user":{"login":"a"}},"repository":{"id":77,"node_id":"R_77"}}`
	push := `{"ref":"refs/heads/master","repository":{"id":77}}`
	t1 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Second)
	for _, d := range []struct {
		del  relay.Delivery
		body string
	}{
		{relay.Delivery{DeliveryID: "d-issue", Event: "issues", Action: "opened", RepoID: 77, ReceivedAt: t1, BodyGzip: gz(t, issue)}, issue},
		{relay.Delivery{DeliveryID: "d-push", Event: "push", RepoID: 77, ReceivedAt: t2, BodyGzip: gz(t, push)}, push},
		{relay.Delivery{DeliveryID: "d-bad", Event: "issues", RepoID: 77, ReceivedAt: t1, BodyGzip: gz(t, "not json")}, "not json"},
	} {
		if err := s.Apply(context.Background(), d.del, []byte(d.body)); err != nil {
			t.Fatalf("%s: %v", d.del.DeliveryID, err)
		}
	}
	if n, err := events.Count(); err != nil || n != 3 {
		t.Fatalf("logged %d (err %v), want 3", n, err)
	}
	for _, id := range []string{"d-issue", "d-push", "d-bad"} {
		if seen, err := s.Seen(id); err != nil || !seen {
			t.Fatalf("Seen(%s) = %v, %v", id, seen, err)
		}
	}
	if c, err := s.Cursor(); err != nil || !c.Equal(t2) {
		t.Fatalf("cursor %v (err %v), want %v", c, err, t2)
	}
	repo, err := cat.Get(77)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := repo.GetIssue("I_1"); err != nil || !ok || got.Title != "pilot" {
		t.Fatalf("issue %+v ok=%v err=%v", got, ok, err)
	}
	// Recording again (a restart re-reading the overlap) adds nothing.
	if err := events.Record(store.LoggedEvent{DeliveryID: "d-push", Event: "push", ReceivedAt: t2, BodyGzip: gz(t, push)}); err != nil {
		t.Fatal(err)
	}
	if n, _ := events.Count(); n != 3 {
		t.Fatalf("duplicate record: %d rows", n)
	}
}

func TestLocalTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "local-token")
	tok, err := loadOrCreateToken(path)
	if err != nil || len(tok) != 2*localTokenBytes {
		t.Fatalf("create: %q %v", tok, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", info.Mode().Perm(), err)
	}
	again, err := loadOrCreateToken(path)
	if err != nil || again != tok {
		t.Fatalf("reload changed the token: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateToken(path); err == nil || !strings.Contains(err.Error(), "readable by others") {
		t.Fatalf("world-readable token accepted: %v", err)
	}
}

// `issuepipe connect` needs only the daemon's address and token file, not
// the daemon's GCP settings.
func TestConnectCommandNeedsOnlyAddressAndToken(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte(`{"repo_id":1}` + "\n"))
	}))
	defer srv.Close()
	t.Setenv("ISSUEPIPE_GCP_PROJECT", "")
	t.Setenv("ISSUEPIPE_TOKEN_FILE", tokenFile)
	t.Setenv("ISSUEPIPE_LISTEN", strings.TrimPrefix(srv.URL, "http://"))
	if err := runConnect("acme/widget"); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" || gotBody != `{"repo":"acme/widget"}` {
		t.Fatalf("auth %q body %q", gotAuth, gotBody)
	}
}
