// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/auth"
	"github.com/marcelocantos/issuepipe/internal/store"
	"github.com/marcelocantos/issuepipe/internal/tesla"
)

// A bad Tesla certificate is an error for the caller to report, not an
// exit: the process goes on serving webhooks.
func TestBadTelemetryCertificateIsAnErrorNotAnExit(t *testing.T) {
	cars, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cars.Close()
	if err := startTelemetry(context.Background(), "127.0.0.1:0", "not a cert", "not a key", []string{"V"}, false, nil, cars); err == nil {
		t.Fatal("a bad certificate was accepted")
	}
}

// A flood of connections on the public telemetry port does not slow the
// webhook listener: they are separate listeners with their own bounds.
func TestTelemetryFloodDoesNotStarveTheWebhookPath(t *testing.T) {
	dir := t.TempDir()
	cat, err := store.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	cars, err := tesla.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cars.Close()
	web, err := serve(serveArgs{ListenAddr: "127.0.0.1:0", Catalog: cat, WebhookSecret: "sekrit", GitHub: &auth.GitHub{BaseURL: "http://127.0.0.1:1"}, Cars: cars, CarToken: "0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	defer web.Server.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cas, err := tesla.TeslaClientCAs()
	if err != nil {
		t.Fatal(err)
	}
	tel := &tesla.Telemetry{Store: cars, VINs: map[string]bool{}, ClientCAs: cas, MaxPending: 4, HandshakeTimeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = tel.Serve(ctx, ln) }()

	// 200 silent connections: four are taken, the rest wait in the kernel
	// (or are refused when its queue is full).
	for range 200 {
		if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
			defer c.Close()
		}
	}
	for range 5 {
		start := time.Now()
		resp, err := http.Get(web.BaseURL + "/health")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || time.Since(start) > time.Second {
			t.Fatalf("/health answered %d after %v during the flood", resp.StatusCode, time.Since(start))
		}
	}
}
