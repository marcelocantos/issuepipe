// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/marcelocantos/issuepipe/internal/ratelog"
	"github.com/marcelocantos/issuepipe/internal/store"
)

// rejectLog limits the log lines a stranger can trigger by posting bad
// signatures or payloads.
var rejectLog ratelog.RateLog

// bodyReadTimeout bounds how long a client may take to send the body.
const bodyReadTimeout = 15 * time.Second

// Handler serves GitHub issues and issue_comment webhooks into a
// store.Catalog.
type Handler struct {
	Secret  string
	Catalog *store.Catalog
	// MaxBody is the max request body size (default 1 MiB).
	MaxBody int64
	// Now stamps tombstones; nil means time.Now.
	Now func() time.Time
}

// ServeHTTP implements http.Handler for POST /webhook/github.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	max := h.MaxBody
	if max <= 0 {
		max = 1 << 20
	}
	// A slow sender must not hold the connection (best effort: not every
	// ResponseWriter supports deadlines).
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
	body, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > max {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	sig := r.Header.Get("X-Hub-Signature-256")
	if err := VerifySignature(h.Secret, body, sig); err != nil {
		rejectLog.Printf("webhook: reject signature: %v", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	event := r.Header.Get("X-GitHub-Event")
	if event == "ping" {
		// Delivery check only.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"event":"ping"}`))
		return
	}
	res, err := Apply(h.Catalog, event, body, h.now())
	if errors.Is(err, ErrBadPayload) {
		rejectLog.Printf("webhook: %v", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("webhook: %v", err)
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	handled, changed := res.Handled, res.Changed
	if !handled {
		// Accept but ignore other events, pull request comments and payloads
		// without stable ids, so GitHub does not retry them.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"ignored":true}`))
		return
	}
	log.Printf("webhook: %s delivery %s changed=%v", event, r.Header.Get("X-GitHub-Delivery"), changed)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if changed {
		_, _ = w.Write([]byte(`{"ok":true,"changed":true}`))
	} else {
		_, _ = w.Write([]byte(`{"ok":true,"changed":false}`))
	}
}

func (h *Handler) now() string {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	return now().UTC().Format(time.RFC3339)
}
