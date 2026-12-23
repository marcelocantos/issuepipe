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
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	logger "github.com/teslamotors/fleet-telemetry/logger"
	"github.com/teslamotors/fleet-telemetry/messages"
	"github.com/teslamotors/fleet-telemetry/protos"
	"github.com/teslamotors/fleet-telemetry/telemetry"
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
	// maxConnections bounds open car sockets. Two cars use two.
	maxConnections = 8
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

	open atomic.Int32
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
	srv := &http.Server{
		Handler:           t,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.Default(),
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
		// Logged by suffix only: a VIN is the owner's to share.
		log.Printf("telemetry: refused a car not on the allowlist (…%s)", tail(vin))
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if t.open.Add(1) > maxConnections {
		t.open.Add(-1)
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	defer t.open.Add(-1)
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has answered.
	}
	defer ws.Close()
	ws.SetReadLimit(telemetry.SizeLimit + 1024)

	if err := t.Store.Connected(vin, true, time.Now().UnixMilli()); err != nil {
		log.Printf("telemetry: %v", err)
	}
	defer func() {
		if err := t.Store.Connected(vin, false, time.Now().UnixMilli()); err != nil {
			log.Printf("telemetry: %v", err)
		}
	}()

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
// fact Jevons needs.
func Signals(p *protos.Payload) []Signal {
	out := make([]Signal, 0, len(p.GetData()))
	for _, d := range p.GetData() {
		if d.GetValue() == nil {
			continue
		}
		kind, value := valueText(d.GetValue())
		out = append(out, Signal{Field: d.GetKey().String(), Kind: kind, Value: value})
	}
	return out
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

func tail(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}
