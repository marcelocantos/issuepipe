// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/ghsig"
)

const testSecret = "sekrit"

type memSink struct {
	mu   sync.Mutex
	docs map[string]Delivery
}

func (m *memSink) Create(_ context.Context, d Delivery) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.docs == nil {
		m.docs = map[string]Delivery{}
	}
	if _, ok := m.docs[d.DeliveryID]; ok {
		return false, nil
	}
	m.docs[d.DeliveryID] = d
	return true, nil
}

func post(t *testing.T, h http.Handler, event, id string, body []byte, sig string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", id)
	req.Header.Set("X-Hub-Signature-256", sig)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func newIngest(sink Sink) *Ingest {
	at := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	return &Ingest{Secret: testSecret, Sink: sink, Now: func() time.Time { return at }}
}

func TestIngestStoresEveryEventOnce(t *testing.T) {
	sink := &memSink{}
	h := newIngest(sink)
	body := []byte(`{"action":"completed","repository":{"id":42,"full_name":"acme/widget"},"workflow_job":{"id":1}}`)
	const id = "5c7a1f60-d2b9-11f0-8000-000000000001"
	rr := post(t, h, "workflow_job", id, body, ghsig.Sign(testSecret, body))
	if rr.Code != http.StatusOK || !bytes.Contains(rr.Body.Bytes(), []byte(`"stored":true`)) {
		t.Fatalf("first delivery: %d %s", rr.Code, rr.Body.String())
	}
	d := sink.docs[id]
	got, err := d.Body()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) || d.Event != "workflow_job" || d.Action != "completed" || d.RepoID != 42 ||
		d.Repo != "acme/widget" || d.Truncated || !d.ExpireAt.Equal(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("stored %+v body %s", d, got)
	}
	// GitHub redelivery reuses the delivery id.
	rr = post(t, h, "workflow_job", id, body, ghsig.Sign(testSecret, body))
	if rr.Code != http.StatusOK || !bytes.Contains(rr.Body.Bytes(), []byte(`"duplicate":true`)) || len(sink.docs) != 1 {
		t.Fatalf("redelivery: %d %s, %d docs", rr.Code, rr.Body.String(), len(sink.docs))
	}
}

func TestIngestRejectsBadRequests(t *testing.T) {
	sink := &memSink{}
	h := newIngest(sink)
	body := []byte(`{"zen":"x"}`)
	good := ghsig.Sign(testSecret, body)
	cases := []struct {
		name, event, id, sig string
		want                 int
	}{
		{"bad signature", "ping", "a-1", "sha256=00", http.StatusUnauthorized},
		{"no event", "", "a-2", good, http.StatusBadRequest},
		{"slash in delivery id", "ping", "a/../b", good, http.StatusBadRequest},
		{"no delivery id", "ping", "", good, http.StatusBadRequest},
	}
	for _, c := range cases {
		if rr := post(t, h, c.event, c.id, body, c.sig); rr.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, rr.Code, c.want)
		}
	}
	if len(sink.docs) != 0 {
		t.Fatalf("rejected requests stored %d docs", len(sink.docs))
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", rr.Code)
	}
}

// randomText is incompressible, so payloads built from it stay large after
// gzip.
func randomText(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n/2)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestOversizedPushKeepsItsSummary(t *testing.T) {
	commits := make([]map[string]any, 0, 2048)
	for i := 0; i < 2048; i++ {
		commits = append(commits, map[string]any{"id": i, "message": randomText(t, 1200)})
	}
	body, err := json.Marshal(map[string]any{
		"ref": "refs/heads/master", "before": "aaa", "after": "bbb",
		"compare":     "https://github.com/acme/widget/compare/aaa...bbb",
		"head_commit": map[string]any{"id": "bbb", "message": "last"},
		"repository":  map[string]any{"id": 42, "full_name": "acme/widget"},
		"commits":     commits,
	})
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	const id = "push-1"
	if rr := post(t, newIngest(sink), "push", id, body, ghsig.Sign(testSecret, body)); rr.Code != http.StatusOK {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	d := sink.docs[id]
	if !d.Truncated || len(d.BodyGzip) > MaxStoredBody {
		t.Fatalf("truncated=%v stored %d bytes", d.Truncated, len(d.BodyGzip))
	}
	got, err := d.Body()
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Ref        string           `json:"ref"`
		After      string           `json:"after"`
		Compare    string           `json:"compare"`
		HeadCommit map[string]any   `json:"head_commit"`
		Commits    []map[string]any `json:"commits"`
		Note       struct {
			Dropped     string `json:"dropped"`
			CommitCount int    `json:"commit_count"`
		} `json:"issuepipe_truncated"`
	}
	if err := json.Unmarshal(got, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Ref != "refs/heads/master" || stored.After != "bbb" || stored.Compare == "" || stored.HeadCommit["id"] != "bbb" ||
		stored.Commits != nil || stored.Note.Dropped != "commits" || stored.Note.CommitCount != 2048 {
		t.Fatalf("stored push %+v", stored)
	}
}

func TestOversizedOtherEventKeepsIdentity(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"action":     "edited",
		"repository": map[string]any{"id": 42, "full_name": "acme/widget"},
		"sender":     map[string]any{"login": "alice"},
		"issue":      map[string]any{"number": 7, "body": randomText(t, 2<<20)},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	if rr := post(t, newIngest(sink), "issues", "big-1", body, ghsig.Sign(testSecret, body)); rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	d := sink.docs["big-1"]
	got, err := d.Body()
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(got, &stored); err != nil {
		t.Fatal(err)
	}
	if !d.Truncated || d.Action != "edited" || d.RepoID != 42 || stored["issue"] != nil ||
		stored["action"] != "edited" || stored["issuepipe_truncated"] == nil {
		t.Fatalf("truncated=%v stored %v", d.Truncated, stored)
	}
}

// A stranger's body is buffered before its signature can be checked, so the
// pre-signature cap is what bounds the ingest's memory per request.
func TestIngestRefusesBodyOverPreSignatureCap(t *testing.T) {
	sink := &memSink{}
	h := newIngest(sink)
	body := bytes.Repeat([]byte("x"), MaxRequestBody+1)
	rr := post(t, h, "ping", "big-1", body, ghsig.Sign(testSecret, body))
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body: %d", rr.Code)
	}
	if len(sink.docs) != 0 {
		t.Fatal("oversize body stored")
	}
}

// A request with no well-formed signature is refused before its body is read.
func TestIngestRefusesMalformedSignatureWithoutReadingBody(t *testing.T) {
	h := newIngest(&memSink{})
	req := httptest.NewRequest(http.MethodPost, "/", &panicReader{})
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-GitHub-Delivery", "a-1")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no signature: %d", rr.Code)
	}
}

type panicReader struct{}

func (*panicReader) Read([]byte) (int, error) { panic("body read before signature shape was checked") }

// A stored payload that expands past MaxRequestBody is an error, never a
// silently shortened body.
func TestDeliveryBodyTooLargeIsAnError(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(bytes.Repeat([]byte("x"), MaxRequestBody+1))
	_ = zw.Close()
	_, err := Delivery{DeliveryID: "d1", BodyGzip: buf.Bytes()}.Body()
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("err=%v, want ErrBodyTooLarge", err)
	}
}
