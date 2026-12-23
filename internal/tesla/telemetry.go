// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	proxyproto "github.com/pires/go-proxyproto"
	logger "github.com/teslamotors/fleet-telemetry/logger"
	"github.com/teslamotors/fleet-telemetry/messages"
	"github.com/teslamotors/fleet-telemetry/protos"
	"github.com/teslamotors/fleet-telemetry/telemetry"
	"golang.org/x/net/netutil"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// teslaProdCA is the CA bundle that signs vehicle client certificates,
// copied unchanged from teslamotors/fleet-telemetry config/files/prod_ca.crt
// (Apache-2.0) at commit 012d543829d4.
//
//go:embed tesla_prod_ca.crt
var teslaProdCA []byte

// TeslaClientCAs is the pool a car's client certificate must chain to.
func TeslaClientCAs() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(teslaProdCA) {
		return nil, errors.New("tesla CA bundle did not parse")
	}
	return pool, nil
}

const (
	// maxConnections bounds authenticated car sockets. Two cars use two.
	maxConnections = 8
	// maxPerVIN bounds one car's sockets: it may reconnect while its old
	// socket lingers, but not take the others' places. A car at the bound
	// that connects again has its oldest socket closed for the new one:
	// the newest is the one it is using (a car whose old socket went
	// silent behind a NAT must not be locked out for idleLimit).
	maxPerVIN = 3
	// maxPending bounds every open connection on the public port, before
	// authentication included: a TCP connection that has not yet proved
	// anything holds one of these. Beyond it the kernel queues the rest
	// and the process spends nothing on them.
	maxPending = 64
	// handshakeLimit is how long a new connection has to finish its TLS
	// handshake and send its request headers; a silent one is closed and
	// its place freed.
	handshakeLimit = 10 * time.Second
	// serverIdle closes a keep-alive connection that has asked nothing.
	serverIdle = 60 * time.Second
	// idleLimit closes a socket that has sent nothing for this long; the
	// car reconnects when it has something to say.
	idleLimit = 15 * time.Minute
)

// Telemetry accepts Fleet Telemetry connections. TLS is terminated here,
// not by Fly's proxy: the car's client certificate is the authentication.
type Telemetry struct {
	Store *Store
	// VINs is the allowlist. A car that is not on it is refused even with
	// a valid Tesla certificate (any Tesla could be pointed here). Empty
	// refuses every car.
	VINs map[string]bool
	// ClientCAs verifies car certificates (TeslaClientCAs in production).
	ClientCAs *x509.CertPool
	// Certificate is this server's certificate, the one whose CA chain the
	// fleet_telemetry_config "ca" field gives the car.
	Certificate tls.Certificate
	// MaxPending and HandshakeTimeout override maxPending and
	// handshakeLimit (tests).
	MaxPending       int
	HandshakeTimeout time.Duration
	// ProxyProtocol says Fly's proxy opens every connection with a PROXY
	// protocol header (fly.toml handlers = ["proxy_proto"]): the client's
	// true address, so one address can be held to maxPerAddr connections.
	// Without it every connection seems to come from the proxy.
	ProxyProtocol bool
	// ProxyPeers are the addresses (CIDR ranges, or single IPs) a PROXY
	// header is believed from; a connection from anywhere else is dropped
	// at accept. Empty means defaultProxyPeers: the range Fly's proxy
	// was seen connecting from, and loopback. It does not tell Fly's proxy
	// from anything else in that range.
	ProxyPeers []string

	mu     sync.Mutex
	open   int
	perVIN map[string]int
	// sockets are each car's admitted sockets, oldest first, the ones a
	// newer connection may evict. An evicted one counts in open and perVIN
	// until its handler returns.
	sockets      map[string][]*socket
	peersSeen    map[string]bool
	refused      atomic.Int64
	notPeerCount atomic.Int64
	// refusals and handshakes are the public port's log lines, each kind
	// held to a few a minute: anyone on the internet can make them.
	refusals   RateLog
	handshakes RateLog
	byAddr     RateLog
	// notPeer is the line for a connection dropped for coming from outside
	// ProxyPeers: if Fly's proxy ever connects from somewhere unexpected,
	// the cars go quiet, and this is the line that says why.
	notPeer RateLog
}

// defaultProxyPeers are where a PROXY header is trusted from by default.
var defaultProxyPeers = []string{
	// Fly's proxy was seen (2026-12-23, syd) connecting from 172.16.5.10;
	// 172.16.0.0/12 leaves room for its other hosts. Loopback is for local
	// runs and tests. If the proxy ever comes from elsewhere the log says
	// "dropped a connection from <address>"; set TESLA_TELEMETRY_PROXY_PEERS.
	"172.16.0.0/12",
	"127.0.0.0/8", "::1/128", // loopback
}

// proxyPolicy is the PROXY protocol policy: every connection must open with
// a header (REQUIRE, pinned here rather than left to the library's default),
// and only a peer in ProxyPeers may send one at all. Others are dropped at
// accept, before they cost a place, and counted in a log line.
func (t *Telemetry) proxyPolicy() (proxyproto.ConnPolicyFunc, error) {
	ranges := t.ProxyPeers
	if len(ranges) == 0 {
		ranges = defaultProxyPeers
	}
	var nets []*net.IPNet
	for _, r := range ranges {
		if ip := net.ParseIP(r); ip != nil { // a single address
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			r = fmt.Sprintf("%s/%d", ip, bits)
		}
		_, n, err := net.ParseCIDR(r)
		if err != nil {
			return nil, fmt.Errorf("proxy peer %q: %w", r, err)
		}
		nets = append(nets, n)
	}
	return func(o proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
		host, _, err := net.SplitHostPort(o.Upstream.String())
		ip := net.ParseIP(host)
		if err != nil || ip == nil {
			return proxyproto.REJECT, fmt.Errorf("%w: unreadable peer address", proxyproto.ErrInvalidUpstream)
		}
		for _, n := range nets {
			if n.Contains(ip) {
				t.notePeer(ip)
				return proxyproto.REQUIRE, nil
			}
		}
		t.notPeer.Printf("telemetry: dropped a connection from %s, outside the PROXY peers (%d so far); if this is Fly's proxy, set TESLA_TELEMETRY_PROXY_PEERS to its range", ip, t.notPeerCount.Add(1))
		return proxyproto.REJECT, fmt.Errorf("%w: not a PROXY peer", proxyproto.ErrInvalidUpstream)
	}, nil
}

// maxPeersNoted bounds the peers noted: a peer in the allowed ranges is
// Fly's proxy (or a neighbour), so few distinct ones are expected.
const maxPeersNoted = 16

// notePeer logs each accepted PROXY peer address the first time it is seen
// (the first maxPeersNoted of them), so the proxy's real source can be read
// off the log and the allowed ranges narrowed to it.
func (t *Telemetry) notePeer(ip net.IP) {
	key := ip.String()
	t.mu.Lock()
	if t.peersSeen == nil {
		t.peersSeen = map[string]bool{}
	}
	fresh := !t.peersSeen[key] && len(t.peersSeen) < maxPeersNoted
	if fresh {
		t.peersSeen[key] = true
	}
	t.mu.Unlock()
	if fresh {
		log.Printf("telemetry: PROXY peer %s accepted (first connection from this address)", key)
	}
}

// proxyV2Only refuses a v1 (text) header: Fly sends v2, and the config says
// v2.
func proxyV2Only(h *proxyproto.Header) error {
	if h.Version != 2 {
		return fmt.Errorf("PROXY header version %d, want 2", h.Version)
	}
	return nil
}

// Mode names how the listener treats client addresses, for the startup log.
func (t *Telemetry) Mode() string {
	if !t.ProxyProtocol {
		return "PROXY protocol OFF: every connection seems to come from Fly's proxy, so the per-address bound is inactive (a fly.toml proxy_proto handler would then make every handshake fail)"
	}
	peers := "Fly's proxy range and loopback only (default)"
	if len(t.ProxyPeers) > 0 {
		peers = "peers " + strings.Join(t.ProxyPeers, ", ") + " only"
	}
	return fmt.Sprintf("PROXY protocol v2 REQUIRED from %s; at most %d connections per client address (IPv6 per /64)", peers, maxPerAddr)
}

// TLSConfig is the server side of the car's mutual TLS.
func (t *Telemetry) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{t.Certificate},
		ClientCAs:    t.ClientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
}

// Serve accepts on ln (a plain TCP listener; TLS is added here) until ctx
// ends.
func (t *Telemetry) Serve(ctx context.Context, ln net.Listener) error {
	pending, hs := t.MaxPending, t.HandshakeTimeout
	if pending <= 0 {
		pending = maxPending
	}
	if hs <= 0 {
		hs = handshakeLimit
	}
	// Under the TLS layer, so a connection holds its place from accept to
	// close, authenticated or not.
	if t.ProxyProtocol {
		policy, err := t.proxyPolicy()
		if err != nil {
			return err
		}
		ln = &perAddr{
			Listener: &proxyproto.Listener{Listener: ln, ConnPolicy: policy, ValidateHeader: proxyV2Only, ReadHeaderTimeout: hs},
			max:      maxPerAddr,
			refused:  &t.byAddr,
		}
	}
	ln = netutil.LimitListener(ln, pending)
	srv := &http.Server{
		Handler: t,
		// net/http gives a new TLS connection this long for its handshake
		// as well as its request headers (ReadHeaderTimeout is its
		// handshake timeout too): a silent connection is closed then and
		// its place freed.
		ReadHeaderTimeout: hs,
		IdleTimeout:       serverIdle,
		// Handshake failures are the commonest line a stranger can make.
		ErrorLog: log.New(&t.handshakes, "", 0),
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	err := srv.Serve(tls.NewListener(ln, t.TLSConfig()))
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

var upgrader = websocket.Upgrader{
	// Cars are not browsers; there is no origin to check.
	CheckOrigin:     func(*http.Request) bool { return true },
	ReadBufferSize:  4096,
	WriteBufferSize: 1024,
}

func (t *Telemetry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		http.Error(w, "client certificate required", http.StatusUnauthorized)
		return
	}
	cert := r.TLS.VerifiedChains[0][0]
	clientType, vin, err := messages.CreateIdentityFromCert(cert)
	if err != nil || clientType != "vehicle_device" {
		http.Error(w, "not a vehicle", http.StatusForbidden)
		return
	}
	if !t.VINs[vin] {
		// Counted, not named: a VIN is the owner's to share, and a stranger
		// with a valid Tesla certificate could make a line each time.
		t.refusals.Printf("telemetry: refused a car not on the allowlist (%d so far)", t.refused.Add(1))
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s := t.enter(vin)
	if s == nil {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	defer t.leave(vin, s)
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has answered.
	}
	defer ws.Close()
	if !t.attach(s, ws) {
		return // a newer socket of this car took its place meanwhile
	}
	ws.SetReadLimit(telemetry.SizeLimit + 1024)

	lg, err := logger.NewBasicLogrusLogger("tesla-telemetry")
	if err != nil {
		log.Printf("telemetry: logger: %v", err)
		return
	}
	identity := &telemetry.RequestIdentity{
		DeviceID:            vin,
		SenderID:            clientType + "." + vin,
		DeviceClientVersion: r.Header.Get("Version"),
	}
	serializer := telemetry.NewBinarySerializer(identity, nil, lg)
	t.readLoop(ws, serializer, vin)
}

// socket is one admitted car socket.
type socket struct {
	ws      *websocket.Conn // nil until upgraded
	evicted bool
}

// enter admits a socket for vin, or returns nil when the process is at its
// bound and the car has no socket to give up. A car at its own bound, or
// at the process's, has its oldest socket closed for the new one. The
// first socket of a car marks it connected; a later one leaves it so.
func (t *Telemetry) enter(vin string) *socket {
	t.mu.Lock()
	defer t.mu.Unlock()
	live := t.sockets[vin]
	if t.open >= maxConnections || len(live) >= maxPerVIN {
		if len(live) == 0 {
			return nil
		}
		oldest := live[0]
		t.sockets[vin] = live[1:]
		oldest.evicted = true
		if oldest.ws != nil {
			// Its read fails at once and its handler leaves.
			_ = oldest.ws.NetConn().Close()
		}
		log.Printf("telemetry: a car connected again at its bound; its oldest socket was closed")
	}
	if t.perVIN == nil {
		t.perVIN = map[string]int{}
		t.sockets = map[string][]*socket{}
	}
	s := &socket{}
	t.sockets[vin] = append(t.sockets[vin], s)
	if t.perVIN[vin] == 0 {
		if err := t.Store.Connected(vin, true, time.Now().UnixMilli()); err != nil {
			log.Printf("telemetry: %v", err)
		}
	}
	t.perVIN[vin]++
	t.open++
	return s
}

// attach records the upgraded connection, so a later socket can evict it;
// false when it was evicted before it got here.
func (t *Telemetry) attach(s *socket, ws *websocket.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	s.ws = ws
	return !s.evicted
}

// leave frees a socket. The car is disconnected only when its last one
// closes: a car that reconnected before its old socket timed out is
// still connected.
func (t *Telemetry) leave(vin string, s *socket) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !s.evicted {
		live := t.sockets[vin]
		for i, x := range live {
			if x == s {
				t.sockets[vin] = append(live[:i:i], live[i+1:]...)
				break
			}
		}
		if len(t.sockets[vin]) == 0 {
			delete(t.sockets, vin)
		}
	}
	t.open--
	if t.perVIN[vin]--; t.perVIN[vin] > 0 {
		return
	}
	delete(t.perVIN, vin)
	if err := t.Store.Connected(vin, false, time.Now().UnixMilli()); err != nil {
		log.Printf("telemetry: %v", err)
	}
}

// readLoop handles each record and answers it. Every record is answered,
// as Tesla's server does: an ack when it was taken, an error frame when it
// could not be read, so the car neither resends forever nor waits.
func (t *Telemetry) readLoop(ws *websocket.Conn, serializer *telemetry.BinarySerializer, vin string) {
	for {
		_ = ws.SetReadDeadline(time.Now().Add(idleLimit))
		msgType, msg, err := ws.ReadMessage()
		if err != nil || msgType != websocket.BinaryMessage {
			return
		}
		record, err := telemetry.NewRecord(serializer, msg, "", false)
		var reply []byte
		switch {
		case isAckable(err):
			// Tesla's server acks these so the car does not resend them
			// forever; there is nothing in them to keep.
			reply = record.Ack()
		case err != nil:
			reply = record.Error(errors.New("incorrect message format"))
		default:
			if p, ok := record.GetProtoMessage().(*protos.Payload); ok && record.TxType == "V" {
				if err := t.Store.Record(vin, payloadTime(p, record), time.Now().UnixMilli(), Signals(p)); err != nil {
					// Not acked: the car keeps the record and sends it again.
					log.Printf("telemetry: store: %v", err)
					continue
				}
			}
			reply = record.Ack()
		}
		_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := ws.WriteMessage(websocket.BinaryMessage, reply); err != nil {
			return
		}
	}
}

func isAckable(err error) bool {
	var unknown *telemetry.UnknownMessageType
	var sender *telemetry.UnauthorizedSenderIDError
	return errors.As(err, &unknown) || errors.As(err, &sender)
}

func payloadTime(p *protos.Payload, r *telemetry.Record) int64 {
	if ts := p.GetCreatedAt(); ts != nil {
		return ts.AsTime().UnixMilli()
	}
	return r.ReceivedTimestamp
}

// Signals turns a record's data into field values. Fields the car sends
// as invalid are kept as such (kind "invalid"): "no destination" is a
// fact Jevons needs. A field number this build does not know is skipped:
// its name would be its number, and a car (or a forged record) could make
// rows without end.
func Signals(p *protos.Payload) []Signal {
	out := make([]Signal, 0, len(p.GetData()))
	for _, d := range p.GetData() {
		if d.GetValue() == nil || !knownField(d.GetKey()) {
			continue
		}
		kind, value := valueText(d.GetValue())
		out = append(out, Signal{Field: d.GetKey().String(), Kind: kind, Value: value})
	}
	return out
}

// knownField is whether f is a field this build's vehicle_data.proto names.
func knownField(f protos.Field) bool {
	return f.Descriptor().Values().ByNumber(f.Number()) != nil
}

func valueText(v *protos.Value) (kind, text string) {
	switch x := v.GetValue().(type) {
	case nil:
		return "invalid", ""
	case *protos.Value_Invalid:
		return "invalid", ""
	case *protos.Value_StringValue:
		return "string", x.StringValue
	case *protos.Value_IntValue:
		return "int", strconv.FormatInt(int64(x.IntValue), 10)
	case *protos.Value_LongValue:
		return "int", strconv.FormatInt(x.LongValue, 10)
	case *protos.Value_FloatValue:
		return floatText(float64(x.FloatValue), 32)
	case *protos.Value_DoubleValue:
		return floatText(x.DoubleValue, 64)
	case *protos.Value_BooleanValue:
		return "bool", strconv.FormatBool(x.BooleanValue)
	case *protos.Value_LocationValue:
		return "location", fmt.Sprintf("%s,%s",
			strconv.FormatFloat(x.LocationValue.GetLatitude(), 'f', -1, 64),
			strconv.FormatFloat(x.LocationValue.GetLongitude(), 'f', -1, 64))
	}
	// Every other member of the oneof is an enum (charging state, gear,
	// detailed charge state, ...): its name.
	m := v.ProtoReflect()
	od := m.Descriptor().Oneofs().ByName("value")
	if fd := m.WhichOneof(od); fd != nil && fd.Kind() == protoreflect.EnumKind {
		ev := m.Get(fd).Enum()
		if name := fd.Enum().Values().ByNumber(ev); name != nil {
			return "enum", string(name.Name())
		}
		return "enum", strconv.Itoa(int(ev))
	}
	return "invalid", ""
}

func floatText(f float64, bits int) (string, string) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "invalid", ""
	}
	return "float", strconv.FormatFloat(f, 'f', -1, bits)
}
