// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package readlimit_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/readlimit"
)

// longPoll waits wait, then answers; it reports whether the request context
// was cancelled while it waited.
func longPoll(wait time.Duration, clear bool, cancelled *bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if clear {
			readlimit.Clear(w)
		}
		select {
		case <-time.After(wait):
			_, _ = w.Write([]byte("late"))
		case <-r.Context().Done():
			*cancelled = true
		}
	})
}

// Measured on this Go version: with the deadline left in place a handler
// that outwaits it is cancelled or not depending on the runtime; Clear makes
// the long poll independent of that.
func TestClearedDeadlineLetsALongPollAnswer(t *testing.T) {
	var cancelled bool
	srv := httptest.NewServer(readlimit.Wrap(longPoll(1500*time.Millisecond, true, &cancelled), 300*time.Millisecond))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "late" || cancelled {
		t.Fatalf("body %q, cancelled %v", b, cancelled)
	}
}

func TestLeftoverDeadlineOnALongPoll(t *testing.T) {
	var cancelled bool
	srv := httptest.NewServer(readlimit.Wrap(longPoll(1500*time.Millisecond, false, &cancelled), 300*time.Millisecond))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Logf("leftover deadline broke the long poll: %v", err)
		return
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	t.Logf("leftover deadline: body %q, cancelled %v", b, cancelled)
}

// A client that connects and sends an unfinished request is dropped by the
// deadline even on a route that never reads a body.
func TestSlowBodyOnARouteThatIgnoresItIsCut(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	})
	srv := httptest.NewServer(readlimit.Wrap(h, 300*time.Millisecond))
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\nabc"))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	_, _ = io.ReadAll(c) // 401, then the server closes after the drain fails
	if time.Since(start) > 3*time.Second {
		t.Fatalf("connection held for %v", time.Since(start))
	}
}
