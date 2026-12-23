// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package readlimit bounds how long a client may take to send a request
// body, on every route a server has.
//
// A handler that answers without reading the body leaves net/http draining
// it, so a client that trickles bytes would hold the connection. Setting the
// deadline in one wrapper around the whole server handler covers every route,
// including 404s, 405s and early 401s.
//
// The deadline is on the connection, and it must only be there while a body
// is unread. Once a request's body is read (at once, for a request with no
// body), net/http starts a background read on the idle connection to notice
// a client that hangs up; a read deadline that fires during that read looks
// like a hang-up, and net/http cancels the connection's context — the
// current request's and every later request's on that keep-alive
// connection. So a request that outlived the deadline would poison the
// connection: a long poll on it would return at once, a lookup would fail.
// Wrap therefore never sets a deadline on a request without a body, clears
// the deadline when the body has been read to its end, and sets it afresh
// after the handler returns only if the body is still unread, for
// net/http's drain.
package readlimit

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// Default bounds how long a client may take to send a request body.
const Default = 20 * time.Second

// Wrap bounds the time a client may take to send each request's body to d.
// Handlers need not (and should not) set or clear read deadlines themselves.
func Wrap(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			// Nothing to read, and net/http's background read is already
			// running: a deadline now would only cancel the connection.
			h.ServeHTTP(w, r)
			return
		}
		rc := http.NewResponseController(w)
		// Best effort: not every ResponseWriter supports deadlines.
		_ = rc.SetReadDeadline(time.Now().Add(d))
		b := &body{ReadCloser: r.Body, rc: rc}
		r.Body = b
		h.ServeHTTP(w, r)
		if !b.done.Load() {
			// The handler left some of the body unread; net/http reads the
			// rest (up to its own limit) before reusing the connection, and
			// a client must not be able to stretch that out. No background
			// read is running while a body is unread, so this is safe.
			_ = rc.SetReadDeadline(time.Now().Add(d))
		}
	})
}

// body clears the read deadline when the request body has been read to its
// end, before net/http's background read can trip over it.
type body struct {
	io.ReadCloser
	rc   *http.ResponseController
	done atomic.Bool
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && !b.done.Swap(true) {
		_ = b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}
