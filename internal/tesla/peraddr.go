// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla

import (
	"errors"
	"net"
	"sync"
)

// maxPerAddr bounds the open connections from one client address, once
// Fly's proxy tells us the address (PROXY protocol). Two cars behind one
// carrier NAT, three sockets each, fit; a flood from one address does not
// crowd them out of the 64 places on the port. An IPv6 client is one
// address per /64: a single host owns a whole /64, so keying on the full
// address would give it as many addresses as it likes.
const maxPerAddr = 6

var errTooManyFromAddr = errors.New("too many connections from one address")

// perAddr wraps a listener whose connections report the true client
// address (a proxyproto.Listener). The address is learned on a
// connection's first Read, in that connection's own goroutine, so a slow
// PROXY header never holds up Accept; a connection over the bound fails
// that Read and is closed by its server, freeing its place at once.
type perAddr struct {
	net.Listener
	max     int
	refused *RateLog

	mu   sync.Mutex
	open map[string]int
}

func (l *perAddr) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &addrConn{Conn: c, l: l}, nil
}

// addrKey is what a client address is counted under: the host without its
// port, an IPv4-mapped IPv6 address as IPv4, and any other IPv6 address as
// its /64.
func addrKey(remote string) string {
	host := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

func (l *perAddr) admit(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[addr] >= l.max {
		return false
	}
	if l.open == nil {
		l.open = map[string]int{}
	}
	l.open[addr]++
	return true
}

func (l *perAddr) release(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[addr]--; l.open[addr] <= 0 {
		delete(l.open, addr)
	}
}

type addrConn struct {
	net.Conn
	l *perAddr

	once     sync.Once
	admitErr error

	mu     sync.Mutex
	addr   string // admitted under this address; "" when not (or released)
	closed bool
}

func (c *addrConn) Read(b []byte) (int, error) {
	c.once.Do(func() {
		host := addrKey(c.Conn.RemoteAddr().String()) // reads the PROXY header
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case c.closed:
			c.admitErr = net.ErrClosed
		case !c.l.admit(host):
			c.admitErr = errTooManyFromAddr
			if c.l.refused != nil {
				c.l.refused.Printf("telemetry: refused a connection: %d already open from its address", c.l.max)
			}
		default:
			c.addr = host
		}
	})
	if c.admitErr != nil {
		return 0, c.admitErr
	}
	return c.Conn.Read(b)
}

func (c *addrConn) Close() error {
	c.mu.Lock()
	addr := c.addr
	c.addr, c.closed = "", true
	c.mu.Unlock()
	if addr != "" {
		c.l.release(addr)
	}
	return c.Conn.Close()
}
