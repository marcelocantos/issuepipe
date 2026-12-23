// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package ratelog limits log lines that strangers can trigger.
package ratelog

import (
	"log"
	"strings"
	"sync"
	"time"
)

// RateLog logs at most Burst lines in each Every window and counts the
// rest, which the next window's first line reports. The telemetry port, the
// webhook endpoints and /v1 are public and answer anyone: a flood of failed handshakes would otherwise
// fill the log (and cost the process the time to write it) one line each.
// The zero value allows 5 lines a minute. It is also an io.Writer, for
// http.Server.ErrorLog.
type RateLog struct {
	Every time.Duration
	Burst int
	// Out is where lines go (default log.Printf).
	Out func(format string, args ...any)

	mu      sync.Mutex
	start   time.Time
	lines   int
	dropped int
}

func (l *RateLog) Printf(format string, args ...any) {
	every, burst, out := l.Every, l.Burst, l.Out
	if every <= 0 {
		every = time.Minute
	}
	if burst <= 0 {
		burst = 5
	}
	if out == nil {
		out = log.Printf
	}
	l.mu.Lock()
	now := time.Now()
	var suppressed int
	if l.start.IsZero() || now.Sub(l.start) >= every {
		suppressed = l.dropped
		l.start, l.lines, l.dropped = now, 0, 0
	}
	l.lines++
	emit := l.lines <= burst
	if !emit {
		l.dropped++
	}
	l.mu.Unlock()
	if suppressed > 0 {
		out("%d more log lines of that kind were suppressed in the last window", suppressed)
	}
	if emit {
		out(format, args...)
	}
}

func (l *RateLog) Write(p []byte) (int, error) {
	l.Printf("%s", strings.TrimSpace(string(p)))
	return len(p), nil
}
