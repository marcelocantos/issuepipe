// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla

import "testing"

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
