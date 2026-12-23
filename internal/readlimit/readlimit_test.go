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

// A long poll (no body) outlives the deadline and still answers, with its
// context intact.
func TestLongPollOutlivesTheDeadline(t *testing.T) {
	var cancelled bool
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
			_, _ = w.Write([]byte("late"))
		case <-r.Context().Done():
			cancelled = true
		}
	})
	srv := httptest.NewServer(readlimit.Wrap(h, 300*time.Millisecond))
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

// A body that trickles in is cut by the deadline while the handler reads it.
func TestSlowBodyIsCutWhileRead(t *testing.T) {
	var readErr error
	done := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		_, readErr = io.ReadAll(r.Body)
	})
	srv := httptest.NewServer(readlimit.Wrap(h, 300*time.Millisecond))
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\nabc"))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("slow body not cut")
	}
	if readErr == nil {
		t.Fatal("read of a trickled body succeeded")
	}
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
