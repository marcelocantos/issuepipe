// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// flyProxy is where Fly's proxy connects to the machine from (seen at
// 172.16.5.10 on 2026-12-23; internal/tesla's defaultProxyPeers holds the
// same range). Only a request from there carries a Fly-Client-IP header
// that Fly wrote; anyone else could write their own.
var flyProxy = netip.MustParsePrefix("172.16.0.0/12")

// ClientSource is the client address the request's rejected tokens are
// budgeted by: the Fly-Client-IP header when the request came through Fly's
// proxy, else the peer address. An IPv6 address counts as its /64, since one
// host owns a whole /64.
func ClientSource(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	if flyProxy.Contains(addr) {
		if c, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("Fly-Client-IP"))); err == nil {
			addr = c.Unmap()
		}
	}
	if addr.Is6() {
		p, _ := addr.Prefix(64)
		return p.String()
	}
	return addr.String()
}
