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
	"sync"
	"time"

	"github.com/marcelocantos/issuepipe/internal/readlimit"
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
	// pipeLease is how long after its last request ends a follower still
	// holds the feed. The Mac asks again the moment it is answered, so a
	// gap this long means it has gone (or is backing off after a failure).
	pipeLease = 10 * time.Second
	// FollowerHeader names the process asking: any stable random string.
	FollowerHeader = "X-Follower"
)

// PipeHandler serves POST /v1/pipe/car: the car.db sqlpipe exchange for
// the one replica that holds Token. The body and the reply are a batch:
// a little-endian uint32 count, then each message as sqlpipe serialises
// it (the same framing as Jevons's /v1/pipe/* handlers).
//
// car.db is one sqlpipe Master with one queue of changes, which every
// exchange flushes. A second follower holding the token would take changes
// the first never sees. So the feed serves one follower at a time, named by
// FollowerHeader: while one is mid-request, or ended its last request less
// than the lease ago, another is refused with 409 and a log line, never
// served part of the stream. (A follower that misses changes would notice
// and converge again; refusing keeps the two from taking turns at that.)
type PipeHandler struct {
	Store *Store
	// Token is the bearer secret the replica presents. Empty disables the
	// handler (404), so a deploy without the secret exposes nothing.
	Token string
	// Wait overrides pipeWait, and Lease pipeLease (tests).
	Wait  time.Duration
	Lease time.Duration

	mu       sync.Mutex
	holder   string
	inflight int
	idleAt   time.Time
	refused  int
	refusals RateLog
}

// admit takes the feed for follower, or says it is held by another.
func (h *PipeHandler) admit(follower string) (release func(), ok bool) {
	lease := h.Lease
	if lease == 0 {
		lease = pipeLease
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holder != follower && (h.inflight > 0 || time.Since(h.idleAt) < lease) {
		h.refused++
		h.refusals.Printf("car pipe: refused a second follower while another holds the feed (%d refused so far)", h.refused)
		return nil, false
	}
	h.holder = follower
	h.inflight++
	return func() {
		h.mu.Lock()
		h.inflight--
		h.idleAt = time.Now()
		h.mu.Unlock()
	}, true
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
	release, ok := h.admit(r.Header.Get(FollowerHeader))
	if !ok {
		http.Error(w, "another follower holds the car feed", http.StatusConflict)
		return
	}
	defer release()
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
	// The request is read: lift the server's read deadline, or it cancels
	// the long poll below (measured on go1.27.4).
	readlimit.Clear(w)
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
