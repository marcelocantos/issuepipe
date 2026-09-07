// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The container is internet-facing on Fly and holds a GitHub token, so the
// image it runs from carries three standing obligations, each checked below.
const (
	// rootUser and rootUID are the identities a USER directive must not name.
	rootUser = "root"
	rootUID  = "0"

	// digestPin is what every FROM must carry so a rebuild cannot silently
	// pick up a different base image than the one that was reviewed.
	digestPin = "@sha256:"

	// goDownloadHost appears in the RUN that fetches the Go toolchain, and
	// checksumVerify is the command that must verify it in the same RUN.
	goDownloadHost = "go.dev/dl"
	checksumVerify = "sha256sum -c"
)

// dockerfileInstructions returns the Dockerfile's instructions with comments
// dropped and line continuations joined, so each element is one instruction.
func dockerfileInstructions(t *testing.T) []string {
	t.Helper()

	_, thisFile, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(thisFile), "..", "..", "Dockerfile")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}

	var instructions []string
	var current strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if continued := strings.HasSuffix(trimmed, `\`); continued {
			current.WriteString(strings.TrimSuffix(trimmed, `\`))
			current.WriteString(" ")
			continue
		}
		current.WriteString(trimmed)
		instructions = append(instructions, current.String())
		current.Reset()
	}
	if current.Len() > 0 {
		instructions = append(instructions, current.String())
	}
	return instructions
}

// TestDockerfileRuntimeStageIsNonRoot proves the shipped runtime stage drops
// root. An internet-facing container holding a GitHub token must not run as
// uid 0 (fleet-exposure finding 7).
func TestDockerfileRuntimeStageIsNonRoot(t *testing.T) {
	// The runtime stage is everything after the last FROM.
	var runtimeStage []string
	for _, ins := range dockerfileInstructions(t) {
		if strings.HasPrefix(strings.ToUpper(ins), "FROM ") {
			runtimeStage = nil
			continue
		}
		runtimeStage = append(runtimeStage, ins)
	}

	var user string
	for _, ins := range runtimeStage {
		if strings.HasPrefix(strings.ToUpper(ins), "USER ") {
			user = strings.TrimSpace(ins[len("USER "):])
		}
	}
	if user == "" {
		t.Fatalf("runtime stage declares no USER, so the container runs as root")
	}

	name, _, _ := strings.Cut(user, ":")
	if name == rootUser || name == rootUID {
		t.Fatalf("runtime stage runs as %q, want a non-root user", user)
	}
}

// TestDockerfileBasesArePinnedByDigest proves no stage floats on a mutable tag.
func TestDockerfileBasesArePinnedByDigest(t *testing.T) {
	froms := 0
	for _, ins := range dockerfileInstructions(t) {
		if !strings.HasPrefix(strings.ToUpper(ins), "FROM ") {
			continue
		}
		froms++
		if !strings.Contains(ins, digestPin) {
			t.Errorf("unpinned base image: %q", ins)
		}
	}
	if froms == 0 {
		t.Fatalf("no FROM instructions found; the Dockerfile parse is wrong")
	}
}

// TestDockerfileVerifiesGoTarball proves the downloaded Go toolchain is
// checksum-verified before it is unpacked into the build image.
func TestDockerfileVerifiesGoTarball(t *testing.T) {
	found := false
	for _, ins := range dockerfileInstructions(t) {
		if !strings.Contains(ins, goDownloadHost) {
			continue
		}
		found = true
		if !strings.Contains(ins, checksumVerify) {
			t.Errorf("Go tarball is fetched without %q in the same RUN: %q", checksumVerify, ins)
		}
	}
	if !found {
		t.Fatalf("no instruction fetches from %s; the Dockerfile parse is wrong", goDownloadHost)
	}
}
