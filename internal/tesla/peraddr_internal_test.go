// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla

import (
	"net"
	"testing"

	"github.com/pires/go-proxyproto"
)

func TestAddrKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.5:4000":            "203.0.113.5",
		"203.0.113.5":                 "203.0.113.5",
		"[::ffff:203.0.113.5]:4000":   "203.0.113.5",
		"[2001:db8:1:2::1]:4000":      "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff:0:0:9]:1": "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:4000":      "2001:db8:1:3::/64",
		"2001:db8:1:2::7":             "2001:db8:1:2::/64",
		"not-an-ip:1":                 "not-an-ip",
	} {
		if got := addrKey(in); got != want {
			t.Errorf("addrKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// The default peers are Fly's proxy range and loopback, not private space at
// large.
func TestDefaultPeersAreNarrow(t *testing.T) {
	policy, err := (&Telemetry{}).proxyPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]bool{
		"172.16.5.10:1": true, "172.31.255.1:1": true, "127.0.0.1:1": true, "[::1]:1": true,
		"10.0.0.5:1": false, "192.168.1.1:1": false, "[fdaa:0:1::2]:1": false, "169.254.1.1:1": false,
		"203.0.113.5:1": false, "172.32.0.1:1": false,
	} {
		a, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := policy(proxyproto.ConnPolicyOptions{Upstream: a})
		if got := p == proxyproto.REQUIRE; got != want {
			t.Errorf("peer %s: accepted=%v, want %v", addr, got, want)
		}
	}
}
