// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package relay carries GitHub webhook deliveries from a scale-to-zero cloud
// ingest to a laptop. The ingest verifies each delivery and appends it to
// Firestore; the laptop's Listener replays everything after its cursor and
// then follows new deliveries as they land. The package has no cgo
// dependencies, so the cloud ingest can import it.
package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/marcelocantos/issuepipe/internal/ghsig"
	"github.com/marcelocantos/issuepipe/internal/ratelog"
)

// Collection is the Firestore collection that holds deliveries.
const Collection = "deliveries"

// MaxStoredBody bounds the gzipped payload so a delivery fits in one
// Firestore document (1 MiB including field names and metadata).
const MaxStoredBody = 900 << 10

// MaxRequestBody bounds the raw request, which is read before the signature
// can be checked (the HMAC needs the whole body), so it is what a stranger
// can make the ingest buffer. GitHub allows payloads up to 25 MB, but the
// events issuepipe uses (issues, issue_comment) are small, and an oversized
// delivery of any event was only ever stored trimmed to identifying fields.
// 8 MiB keeps nearly every push whole while cutting the stranger's cost to a
// third. A larger delivery is refused with 413 and shows as failed in
// GitHub, whence it can be redelivered after a deliberate change here.
const MaxRequestBody = 8 << 20

// bodyReadTimeout bounds how long a client may take to send the body.
const bodyReadTimeout = 20 * time.Second

// rejectLog limits the log lines a stranger can trigger.
var rejectLog ratelog.RateLog

// DefaultRetention is how long a delivery stays in Firestore before its TTL
// removes it. A laptop offline for longer recovers current issue state by
// backfill instead.
const DefaultRetention = 7 * 24 * time.Hour

// Delivery is one GitHub webhook delivery as stored in Firestore. The
// document id is the X-GitHub-Delivery GUID, so a redelivery cannot create a
// second document.
type Delivery struct {
	DeliveryID string `firestore:"delivery_id"`
	Event      string `firestore:"event"`
	// Action, RepoID and Repo are copied out of the payload for filtering;
	// they are empty or zero for events that lack them.
	Action string `firestore:"action"`
	RepoID int64  `firestore:"repo_id"`
	Repo   string `firestore:"repo"`
	// BodyGzip is the exact request body, gzipped. The signature was
	// verified over the uncompressed bytes.
	BodyGzip []byte `firestore:"body_gz"`
	// Truncated is set when the payload was too large to store whole and
	// was trimmed (see compressForStore). The trimmed body carries an
	// "issuepipe_truncated" object saying what was dropped.
	Truncated bool `firestore:"truncated"`
	// ReceivedAt is set by Firestore at commit (server timestamp).
	ReceivedAt time.Time `firestore:"received_at,serverTimestamp"`
	// ExpireAt drives the Firestore TTL policy.
	ExpireAt time.Time `firestore:"expire_at"`
}

// ErrBodyTooLarge marks a stored delivery whose payload is larger than
// MaxRequestBody once uncompressed; it is never truncated silently.
var ErrBodyTooLarge = errors.New("payload larger than the 8 MiB limit")

// Body returns the uncompressed payload.
func (d Delivery) Body() ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(d.BodyGzip))
	if err != nil {
		return nil, fmt.Errorf("delivery %s: %w", d.DeliveryID, err)
	}
	defer zr.Close()
	body, err := io.ReadAll(io.LimitReader(zr, MaxRequestBody+1))
	if err != nil {
		return nil, fmt.Errorf("delivery %s: %w", d.DeliveryID, err)
	}
	if len(body) > MaxRequestBody {
		return nil, fmt.Errorf("delivery %s: %w", d.DeliveryID, ErrBodyTooLarge)
	}
	return body, nil
}

// Sink stores a delivery. Create reports false, with no error, when a
// delivery with the same id is already stored.
type Sink interface {
	Create(ctx context.Context, d Delivery) (bool, error)
}

// Ingest is the cloud HTTP endpoint GitHub delivers to.
type Ingest struct {
	Secret string
	Sink   Sink
	// Retention defaults to DefaultRetention.
	Retention time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
}

func (h *Ingest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		_, _ = w.Write([]byte("ok"))
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Cheap checks before buffering anything: a delivery GitHub signed has
	// all of these, a stranger's usually does not.
	if !wellFormedSignature(r.Header.Get("X-Hub-Signature-256")) {
		rejectLog.Printf("ingest: reject delivery without a well-formed signature")
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("X-GitHub-Event") == "" || !validDeliveryID(r.Header.Get("X-GitHub-Delivery")) {
		http.Error(w, "missing X-GitHub-Event or invalid X-GitHub-Delivery", http.StatusBadRequest)
		return
	}
	if r.ContentLength > MaxRequestBody {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBody+1))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if len(body) > MaxRequestBody {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err := ghsig.Verify(h.Secret, body, r.Header.Get("X-Hub-Signature-256")); err != nil {
		rejectLog.Printf("ingest: reject signature: %v", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	id := r.Header.Get("X-GitHub-Delivery")
	if event == "" || !validDeliveryID(id) {
		http.Error(w, "missing X-GitHub-Event or invalid X-GitHub-Delivery", http.StatusBadRequest)
		return
	}
	var meta struct {
		Action     string `json:"action"`
		Repository struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	// Metadata is best effort: some events have no repository or action,
	// and the body is stored either way.
	_ = json.Unmarshal(body, &meta)

	stored, truncated, err := compressForStore(event, body)
	if err != nil {
		log.Printf("ingest: compress delivery %s: %v", id, err)
		http.Error(w, "compress", http.StatusInternalServerError)
		return
	}
	if truncated {
		log.Printf("ingest: delivery %s (%s, %d bytes) trimmed to fit", id, event, len(body))
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	retention := h.Retention
	if retention <= 0 {
		retention = DefaultRetention
	}
	created, err := h.Sink.Create(r.Context(), Delivery{
		DeliveryID: id,
		Event:      event,
		Action:     meta.Action,
		RepoID:     meta.Repository.ID,
		Repo:       meta.Repository.FullName,
		BodyGzip:   stored,
		Truncated:  truncated,
		ExpireAt:   now().Add(retention),
	})
	if err != nil {
		log.Printf("ingest: store delivery %s: %v", id, err)
		// 5xx makes the delivery show as failed in GitHub, so it can be
		// redelivered.
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	log.Printf("ingest: %s %s %s repo=%s stored=%v", id, event, meta.Action, meta.Repository.FullName, created)
	w.Header().Set("Content-Type", "application/json")
	if created {
		_, _ = w.Write([]byte(`{"ok":true,"stored":true}`))
	} else {
		_, _ = w.Write([]byte(`{"ok":true,"stored":false,"duplicate":true}`))
	}
}

// wellFormedSignature reports whether header looks like "sha256=<64 hex>".
func wellFormedSignature(header string) bool {
	const prefix = "sha256="
	h := strings.TrimSpace(header)
	if !strings.HasPrefix(h, prefix) || len(h) != len(prefix)+64 {
		return false
	}
	_, err := hex.DecodeString(h[len(prefix):])
	return err == nil
}

// validDeliveryID accepts GitHub's delivery GUIDs. The id becomes a
// Firestore document id, which must not contain "/".
func validDeliveryID(id string) bool {
	if id == "" || len(id) > maxDeliveryIDLen {
		return false
	}
	for _, c := range id {
		if !(c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// maxDeliveryIDLen is generous: GitHub's GUIDs are 36 characters.
const maxDeliveryIDLen = 64

// compressForStore gzips body for storage. A payload too large for one
// Firestore document is never refused, since a refusal would lose the
// event: a push drops its commits array and keeps its summary, and any other
// event keeps only its identifying top-level fields. Either way the stored
// body gains an "issuepipe_truncated" object so the laptop knows to fetch
// the full object from GitHub's API.
func compressForStore(event string, body []byte) ([]byte, bool, error) {
	gz, err := gzipBytes(body)
	if err != nil || len(gz) <= MaxStoredBody {
		return gz, false, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		top = map[string]json.RawMessage{}
	}
	note := map[string]any{"reason": "size", "original_bytes": len(body)}
	if event == "push" {
		var commits []json.RawMessage
		_ = json.Unmarshal(top["commits"], &commits)
		delete(top, "commits")
		note["dropped"] = "commits"
		note["commit_count"] = len(commits)
		if gz, err := marshalGzip(top, note); err != nil || len(gz) <= MaxStoredBody {
			return gz, true, err
		}
	}
	stub := map[string]json.RawMessage{}
	for _, k := range []string{"action", "ref", "before", "after", "repository", "organization", "sender", "installation"} {
		if v, ok := top[k]; ok {
			stub[k] = v
		}
	}
	note["dropped"] = "all but identifying fields"
	gz, err = marshalGzip(stub, note)
	return gz, true, err
}

func marshalGzip(top map[string]json.RawMessage, note map[string]any) ([]byte, error) {
	n, err := json.Marshal(note)
	if err != nil {
		return nil, err
	}
	top["issuepipe_truncated"] = n
	b, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}
	return gzipBytes(b)
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
