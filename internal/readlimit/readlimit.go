// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package readlimit puts a read deadline on every request a server takes.
//
// A handler that answers without reading the body leaves net/http draining
// it with no deadline of its own, so a client that trickles bytes holds the
// connection. Setting the deadline in one wrapper around the whole server
// handler covers every route, including 404s, 405s and early 401s.
package readlimit

import (
	"net/http"
	"time"
)

// Default bounds how long a client may take to send a request.
const Default = 20 * time.Second

// Wrap sets a read deadline d ahead on each request before h runs. A handler
// that waits for a long time after reading its request (a long poll) calls
// Clear once the request is read.
func Wrap(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Best effort: not every ResponseWriter supports deadlines.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
		h.ServeHTTP(w, r)
	})
}

// Clear removes the read deadline. Call it after the request is fully read
// and before waiting, so the wait is not cut by a deadline meant for the
// upload.
func Clear(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}
