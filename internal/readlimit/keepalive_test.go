// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package readlimit_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/issuepipe/internal/readlimit"
)

// keepAliveServer answers /fast with whether the request arrived with its
// context already cancelled, and /slow (and /slowread, after reading the
// body) after outliving the read deadline.
func keepAliveServer(t *testing.T, deadline, slow time.Duration) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/fast", func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Err() != nil {
			_, _ = w.Write([]byte("born cancelled"))
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		// A long poll or a slow GitHub lookup: no body, long work.
		time.Sleep(slow)
		if r.Context().Err() != nil {
			_, _ = w.Write([]byte("cancelled mid-handler"))
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/slowread", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(slow):
			_, _ = w.Write([]byte("ok"))
		case <-r.Context().Done():
			_, _ = w.Write([]byte("cancelled mid-handler"))
		}
	})
	mux.HandleFunc("/slowignore", func(w http.ResponseWriter, r *http.Request) {
		// Never reads its body: net/http drains it after the handler.
		time.Sleep(slow)
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(readlimit.Wrap(mux, deadline))
	t.Cleanup(srv.Close)
	return srv
}

// do sends one request and reports the body and whether the connection
// was reused.
func do(t *testing.T, c *http.Client, method, url, body string) (string, bool) {
	t.Helper()
	var reused bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
	})
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return string(b), reused
}

// A request that outlives the read deadline must not cancel the requests
// that follow it on the same keep-alive connection (net/http cancels the
// connection's context when its background read hits the deadline).
func TestSlowRequestDoesNotPoisonKeepAlive(t *testing.T) {
	for _, slow := range []struct{ method, path, body string }{
		{http.MethodGet, "/slow", ""},
		{http.MethodPost, "/slowread", "payload"},
		{http.MethodPost, "/slowignore", "payload"},
	} {
		t.Run(slow.path, func(t *testing.T) {
			srv := keepAliveServer(t, 200*time.Millisecond, 600*time.Millisecond)
			c := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}}
			defer c.CloseIdleConnections()
			if got, _ := do(t, c, http.MethodGet, srv.URL+"/fast", ""); got != "ok" {
				t.Fatalf("first fast: %q", got)
			}
			if got, _ := do(t, c, slow.method, srv.URL+slow.path, slow.body); got != "ok" {
				t.Errorf("slow: %q", got)
			}
			for i := 0; i < 2; i++ {
				got, reused := do(t, c, http.MethodGet, srv.URL+"/fast", "")
				if got != "ok" {
					t.Errorf("fast #%d after slow (reused conn %v): %q", i+2, reused, got)
				}
			}
		})
	}
}
