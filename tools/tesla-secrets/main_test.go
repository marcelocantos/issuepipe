// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeVault is a keychain in memory that can fail the nth store.
type fakeVault struct {
	items   map[string]string
	stores  int
	failNth int
	// leaky makes remove fail for one account.
	stuck string
}

func (v *fakeVault) key(s, a string) string { return s + "/" + a }
func (v *fakeVault) store(s, a, secret string) error {
	v.stores++
	if v.stores == v.failNth {
		// A write that did not read back is still in the keychain.
		v.items[v.key(s, a)] = secret
		return errors.New("keychain write failed")
	}
	v.items[v.key(s, a)] = secret
	return nil
}
func (v *fakeVault) load(s, a string) (string, error) {
	if x, ok := v.items[v.key(s, a)]; ok {
		return x, nil
	}
	return "", errors.New("none")
}
func (v *fakeVault) remove(s, a string) error {
	if a == v.stuck {
		return errors.New("refused")
	}
	delete(v.items, v.key(s, a))
	return nil
}

// A failure partway leaves nothing behind, so the run can be repeated.
func TestGenIsAllOrNothing(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.pem")
	v := &fakeVault{items: map[string]string{}, failNth: 3}
	if err := generate(v, []string{"example.test"}, ca); err == nil {
		t.Fatal("a failed keychain write was not reported")
	}
	if len(v.items) != 0 {
		t.Fatalf("a failed run left %d keychain items", len(v.items))
	}
	if _, err := os.Stat(ca); err == nil {
		t.Fatal("a failed run left a CA file")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(ca), ".ca-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	// Run again: it works, and writes the CA.
	v.failNth = 0
	if err := generate(v, []string{"example.test"}, ca); err != nil {
		t.Fatalf("the repeat failed: %v", err)
	}
	if len(v.items) != 3 {
		t.Fatalf("%d items", len(v.items))
	}
	b, err := os.ReadFile(ca)
	if err != nil || !strings.HasPrefix(string(b), "-----BEGIN CERTIFICATE-----") || strings.Contains(string(b), "PRIVATE") {
		t.Fatalf("CA file: %v %q", err, b)
	}
	// And refuses to overwrite.
	if err := generate(v, []string{"example.test"}, ca); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrite: %v", err)
	}
}

func TestGenSaysWhatItCouldNotRemove(t *testing.T) {
	v := &fakeVault{items: map[string]string{}, failNth: 3, stuck: "telemetry-key"}
	err := generate(v, []string{"example.test"}, filepath.Join(t.TempDir(), "ca.pem"))
	if err == nil || !strings.Contains(err.Error(), "telemetry-key could not be removed") {
		t.Fatalf("err = %v", err)
	}
}

// fly's own output can quote what it was given: none of it is shown, and
// only its exit status is reported.
func TestStageNeverShowsFlysOutput(t *testing.T) {
	const secret = "SUPERSECRETVALUE"
	bin := filepath.Join(t.TempDir(), "fly")
	script := "#!/bin/sh\ncat >/dev/null\necho " + secret + " >&2\necho " + secret + "\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Capture this process's stderr to see that nothing reaches it.
	r, w, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = w
	err := runFly(bin, "app", strings.NewReader("K="+secret+"\n"))
	os.Stderr = old
	w.Close()
	out := make([]byte, 4096)
	n, _ := r.Read(out)
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(string(out[:n]), secret) {
		t.Fatalf("fly's output leaked: %v %q", err, out[:n])
	}
	if err := runFly(filepath.Join(t.TempDir(), "missing"), "app", strings.NewReader("")); err == nil || err.Error() != "could not run fly" {
		t.Fatalf("missing fly: %v", err)
	}
}

// gen never replaces a CA file that is already there, even with an empty
// keychain: that file is in the cars' telemetry config.
func TestGenKeepsAnExistingCAFile(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte("the cars' CA"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := &fakeVault{items: map[string]string{}}
	if err := generate(v, []string{"example.test"}, ca); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("gen over an existing CA file: %v", err)
	}
	if b, _ := os.ReadFile(ca); string(b) != "the cars' CA" {
		t.Fatalf("the CA file was replaced: %q", b)
	}
	if len(v.items) != 0 {
		t.Fatalf("%d keychain items made", len(v.items))
	}
}
