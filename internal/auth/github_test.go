// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package auth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/marcelocantos/issuepipe/internal/auth"
)

func TestResolveAndIsolation(t *testing.T) {
	// Fake GitHub: token "alice" → user 1, repos {100, 200}
	// token "bob" → user 2, repos {200, 300}
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		switch auth.BearerToken(r) {
		case "alice":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "alice"})
		case "bob":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "login": "bob"})
		default:
			http.Error(w, "nope", http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		var repos []map[string]any
		switch auth.BearerToken(r) {
		case "alice":
			repos = []map[string]any{{"id": 100}, {"id": 200}}
		case "bob":
			repos = []map[string]any{{"id": 200}, {"id": 300}}
		default:
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(repos)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	g := &auth.GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TTL: 0}

	userA, idsA, err := g.Resolve(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if userA.ID != 1 || userA.Login != "alice" {
		t.Fatalf("alice user: %+v", userA)
	}
	if _, ok := idsA[100]; !ok {
		t.Fatal("alice missing repo 100")
	}
	if _, ok := idsA[300]; ok {
		t.Fatal("alice must not see repo 300")
	}

	userB, idsB, err := g.Resolve(context.Background(), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if userB.ID != 2 {
		t.Fatalf("bob id=%d", userB.ID)
	}
	if _, ok := idsB[100]; ok {
		t.Fatal("bob must not see repo 100 (alice-only)")
	}
	if _, ok := idsB[300]; !ok {
		t.Fatal("bob missing 300")
	}

	// Isolation: alice cannot access 300; bob cannot access 100.
	ok, _, err := g.CanAccess(context.Background(), "alice", 300)
	if err != nil || ok {
		t.Fatalf("alice access 300: ok=%v err=%v", ok, err)
	}
	ok, _, err = g.CanAccess(context.Background(), "bob", 100)
	if err != nil || ok {
		t.Fatalf("bob access 100: ok=%v err=%v", ok, err)
	}
	ok, _, err = g.CanAccess(context.Background(), "alice", 100)
	if err != nil || !ok {
		t.Fatalf("alice access 100: ok=%v err=%v", ok, err)
	}

	_, _, err = g.Resolve(context.Background(), "evil")
	if err == nil {
		t.Fatal("expected unauthorized")
	}
}

func TestBearerToken(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer tok123")
	if auth.BearerToken(r) != "tok123" {
		t.Fatal(auth.BearerToken(r))
	}
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2.Header.Set("X-GitHub-Token", "x")
	if auth.BearerToken(r2) != "x" {
		t.Fatal(auth.BearerToken(r2))
	}
}
