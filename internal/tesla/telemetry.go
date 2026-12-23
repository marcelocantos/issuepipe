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
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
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
	// socket lingers, but not take the others' places.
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

	mu      sync.Mutex
	open    int
	perVIN  map[string]int
	refused atomic.Int64
	// refusals and handshakes are the public port's log lines, each kind
	// held to a few a minute: anyone on the internet can make them.
	refusals   RateLog
	handshakes RateLog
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
	if !t.enter(vin) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	defer t.leave(vin)
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has answered.
	}
	defer ws.Close()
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

// enter admits a socket for vin unless the process or the car is at its
// bound. The first socket of a car marks it connected; a later one leaves
// it so.
func (t *Telemetry) enter(vin string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open >= maxConnections || t.perVIN[vin] >= maxPerVIN {
		return false
	}
	if t.perVIN == nil {
		t.perVIN = map[string]int{}
	}
	if t.perVIN[vin] == 0 {
		if err := t.Store.Connected(vin, true, time.Now().UnixMilli()); err != nil {
			log.Printf("telemetry: %v", err)
		}
	}
	t.perVIN[vin]++
	t.open++
	return true
}

// leave frees a socket. The car is disconnected only when its last one
// closes: a car that reconnected before its old socket timed out is
// still connected.
func (t *Telemetry) leave(vin string) {
	t.mu.Lock()
	defer t.mu.Unlock()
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
