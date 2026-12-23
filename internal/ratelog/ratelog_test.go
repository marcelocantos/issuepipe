// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package ratelog_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/ratelog"
)

func collect(lines *[]string) func(string, ...any) {
	return func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) }
}

func TestBurstThenSuppressedThenReported(t *testing.T) {
	var lines []string
	l := &ratelog.RateLog{Every: 50 * time.Millisecond, Burst: 3, Out: collect(&lines)}
	for i := 0; i < 10; i++ {
		l.Printf("line %d", i)
	}
	if len(lines) != 3 || lines[2] != "line 2" {
		t.Fatalf("first window: %q", lines)
	}
	time.Sleep(70 * time.Millisecond)
	l.Printf("next")
	if len(lines) != 5 || !strings.HasPrefix(lines[3], "7 more log lines") || lines[4] != "next" {
		t.Fatalf("second window: %q", lines)
	}
}

func TestZeroValueAllowsFiveLines(t *testing.T) {
	var lines []string
	l := &ratelog.RateLog{Out: collect(&lines)}
	for i := 0; i < 9; i++ {
		l.Printf("x")
	}
	if len(lines) != 5 {
		t.Fatalf("%d lines, want 5", len(lines))
	}
}

func TestWriteIsRateLimitedAndTrimmed(t *testing.T) {
	var lines []string
	l := &ratelog.RateLog{Burst: 1, Out: collect(&lines)}
	n, err := l.Write([]byte("handshake failed\n"))
	if n != 17 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	_, _ = l.Write([]byte("again\n"))
	if len(lines) != 1 || lines[0] != "handshake failed" {
		t.Fatalf("lines %q", lines)
	}
}
