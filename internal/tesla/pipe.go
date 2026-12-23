// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
)

const (
	// pipeMaxBody bounds a replica's request. A replica sends a hello and
	// bucket hashes, never row data.
	pipeMaxBody = 1 << 20
	// pipeWait is how long a request with nothing to say waits for the next
	// change before answering empty: a long poll, so the Mac hears a change
	// within a second without asking every second. Under Fly's proxy idle
	// limit (60 s).
	pipeWait = 25 * time.Second
)

// PipeHandler serves POST /v1/pipe/car: the car.db sqlpipe exchange for
// the one replica that holds Token. The body and the reply are a batch:
// a little-endian uint32 count, then each message as sqlpipe serialises
// it (the same framing as Jevons's /v1/pipe/* handlers).
type PipeHandler struct {
	Store *Store
	// Token is the bearer secret the replica presents. Empty disables the
	// handler (404), so a deploy without the secret exposes nothing.
	Token string
	// Wait overrides pipeWait (tests).
	Wait time.Duration
}

func (h *PipeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Token == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !tokenMatches(r.Header.Get("Authorization"), h.Token) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, pipeMaxBody+1))
	if err != nil || len(body) > pipeMaxBody {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	msgs, err := unpack(body)
	if err != nil {
		http.Error(w, "bad batch", http.StatusBadRequest)
		return
	}
	wait := h.Wait
	if wait == 0 {
		wait = pipeWait
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		out, changed, err := h.Store.exchange(msgs)
		if err != nil {
			log.Printf("car pipe: %v", err)
			http.Error(w, "exchange failed", http.StatusInternalServerError)
			return
		}
		// Answer at once when there is anything to say or the replica spoke.
		if len(out) > 0 || len(msgs) > 0 {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(batch(out))
			return
		}
		select {
		case <-changed:
			// Flush again: the change is now in the master's queue.
		case <-deadline.C:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(batch(nil))
			return
		case <-r.Context().Done():
			return
		}
	}
}

// exchange flushes committed changes and answers the replica's messages,
// under the store lock. It also returns the channel that closes on the
// next change, taken under the same lock so no change slips between the
// flush and the wait.
func (s *Store) exchange(msgs []sqlpipe.Message) ([]sqlpipe.OutMessage, <-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, err := s.master.Flush()
	if err != nil {
		return nil, nil, err
	}
	for _, m := range msgs {
		switch m.(type) {
		case sqlpipe.HelloMsg, sqlpipe.BucketHashesMsg:
			// A convergence round's diff carries every change already
			// committed; the flushed changesets would repeat them.
			out = nil
		}
		reply, err := s.master.HandleMessage(m)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, reply...)
	}
	return out, s.changed, nil
}

// tokenMatches compares in constant time. Both sides are hashed first so
// the comparison does not leak the token's length either.
func tokenMatches(header, token string) bool {
	got, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || got == "" {
		return false
	}
	a := sha256.Sum256([]byte(got))
	b := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func batch(out []sqlpipe.OutMessage) []byte {
	raw := binary.LittleEndian.AppendUint32(nil, uint32(len(out)))
	for _, m := range out {
		raw = append(raw, sqlpipe.Serialize(m.Msg)...)
	}
	return raw
}

func unpack(data []byte) ([]sqlpipe.Message, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if len(data) < 4 {
		return nil, errors.New("missing batch count")
	}
	count := binary.LittleEndian.Uint32(data)
	data = data[4:]
	var msgs []sqlpipe.Message
	for range count {
		if len(data) < 4 {
			return nil, errors.New("missing message size")
		}
		n := int(binary.LittleEndian.Uint32(data)) + 4
		if n > len(data) || n < 5 {
			return nil, errors.New("incomplete message")
		}
		msg, err := sqlpipe.Deserialize(data[:n])
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, msg)
		data = data[n:]
	}
	if len(data) != 0 {
		return nil, errors.New("trailing batch data")
	}
	return msgs, nil
}
