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
// crowd them out of the 64 places on the port.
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
		host := c.Conn.RemoteAddr().String() // reads the PROXY header
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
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
