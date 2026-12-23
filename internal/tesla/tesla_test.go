// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/marcelocantos/issuepipe/internal/readlimit"
	"github.com/marcelocantos/issuepipe/internal/tesla"
	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
	proxyproto "github.com/pires/go-proxyproto"
	"github.com/teslamotors/fleet-telemetry/messages"
	"github.com/teslamotors/fleet-telemetry/protos"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testVIN = "5YJ3TEST000000001"

// issuer makes a CA. A CA named "TeslaMotors" is one fleet-telemetry
// recognises as issuing vehicle certificates.
func issuer(t *testing.T, cn string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert, key
}

func leaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, cn string, usage x509.ExtKeyUsage, ip net.IP) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

type rig struct {
	store    *tesla.Store
	addr     string
	serverCA *x509.CertPool
	carCA    *x509.Certificate
	carKey   *ecdsa.PrivateKey
}

func newRig(t *testing.T, allowed ...string) *rig { return newRigWith(t, nil, allowed...) }

// newRigWith is newRig with a chance to set the listener's bounds first.
func newRigWith(t *testing.T, tune func(*tesla.Telemetry), allowed ...string) *rig {
	t.Helper()
	store, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srvCA, srvKey := issuer(t, "test server CA")
	carCA, carKey := issuer(t, "TeslaMotors")
	cars := x509.NewCertPool()
	cars.AddCert(carCA)
	vins := map[string]bool{}
	for _, v := range allowed {
		vins[v] = true
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tel := &tesla.Telemetry{
		Store:       store,
		VINs:        vins,
		ClientCAs:   cars,
		Certificate: leaf(t, srvCA, srvKey, "telemetry", x509.ExtKeyUsageServerAuth, net.IPv4(127, 0, 0, 1)),
	}
	if tune != nil {
		tune(tel)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = tel.Serve(ctx, ln) }()
	pool := x509.NewCertPool()
	pool.AddCert(srvCA)
	return &rig{store: store, addr: ln.Addr().String(), serverCA: pool, carCA: carCA, carKey: carKey}
}

func (r *rig) dial(t *testing.T, cert *tls.Certificate) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	cfg := &tls.Config{RootCAs: r.serverCA}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	d := websocket.Dialer{TLSClientConfig: cfg, HandshakeTimeout: 5 * time.Second}
	return d.Dial("wss://"+r.addr+"/", nil)
}

func record(t *testing.T, vin, txid string, data ...*protos.Datum) []byte {
	t.Helper()
	payload, err := proto.Marshal(&protos.Payload{Data: data, CreatedAt: timestamppb.Now(), Vin: vin})
	if err != nil {
		t.Fatal(err)
	}
	msg := messages.StreamMessage{
		TXID:         []byte(txid),
		SenderID:     []byte("vehicle_device." + vin),
		MessageTopic: []byte("V"),
		Payload:      payload,
	}
	b, err := msg.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func datum(f protos.Field, v *protos.Value) *protos.Datum { return &protos.Datum{Key: f, Value: v} }

func TestCarRecordBecomesFacts(t *testing.T) {
	r := newRig(t, testVIN)
	car := leaf(t, r.carCA, r.carKey, testVIN, x509.ExtKeyUsageClientAuth, nil)
	ws, _, err := r.dial(t, &car)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	send := record(t, testVIN, "tx-1",
		datum(protos.Field_DestinationName, &protos.Value{Value: &protos.Value_StringValue{StringValue: "Home"}}),
		datum(protos.Field_MinutesToArrival, &protos.Value{Value: &protos.Value_DoubleValue{DoubleValue: 12.5}}),
		datum(protos.Field_ExpectedEnergyPercentAtTripArrival, &protos.Value{Value: &protos.Value_IntValue{IntValue: 41}}),
		datum(protos.Field_DetailedChargeState, &protos.Value{Value: &protos.Value_DetailedChargeStateValue{DetailedChargeStateValue: protos.DetailedChargeStateValue_DetailedChargeStateCharging}}),
		datum(protos.Field_Location, &protos.Value{Value: &protos.Value_LocationValue{LocationValue: &protos.LocationValue{Latitude: -33.5, Longitude: 151.25}}}),
		datum(protos.Field_RouteTrafficMinutesDelay, &protos.Value{Value: &protos.Value_Invalid{Invalid: true}}),
	)
	if err := ws.WriteMessage(websocket.BinaryMessage, send); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, ack, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("no ack: %v", err)
	}
	if !bytes.Contains(ack, []byte("tx-1")) {
		t.Fatalf("ack does not name the record: %q", ack)
	}
	got, err := r.store.Signals(testVIN)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]tesla.Signal{
		"DestinationName":                    {"DestinationName", "string", "Home"},
		"MinutesToArrival":                   {"MinutesToArrival", "float", "12.5"},
		"ExpectedEnergyPercentAtTripArrival": {"ExpectedEnergyPercentAtTripArrival", "int", "41"},
		"DetailedChargeState":                {"DetailedChargeState", "enum", "DetailedChargeStateCharging"},
		"Location":                           {"Location", "location", "-33.5,151.25"},
		"RouteTrafficMinutesDelay":           {"RouteTrafficMinutesDelay", "invalid", ""},
	}
	for f, w := range want {
		if got[f] != w {
			t.Errorf("%s = %+v, want %+v", f, got[f], w)
		}
	}
}

func TestCarNotOnTheAllowlistIsRefused(t *testing.T) {
	r := newRig(t, testVIN)
	other := leaf(t, r.carCA, r.carKey, "5YJ3OTHER00000002", x509.ExtKeyUsageClientAuth, nil)
	_, resp, err := r.dial(t, &other)
	if err == nil {
		t.Fatal("an unlisted car connected")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("want 403, got %v (%v)", resp, err)
	}
}

func TestCertificateFromAnotherCAIsRefused(t *testing.T) {
	r := newRig(t, testVIN)
	fakeCA, fakeKey := issuer(t, "TeslaMotors") // right name, wrong key
	forged := leaf(t, fakeCA, fakeKey, testVIN, x509.ExtKeyUsageClientAuth, nil)
	if _, _, err := r.dial(t, &forged); err == nil {
		t.Fatal("a forged certificate connected")
	}
	if _, _, err := r.dial(t, nil); err == nil {
		t.Fatal("a connection without a certificate was accepted")
	}
}

func TestProductionCABundleParses(t *testing.T) {
	if _, err := tesla.TeslaClientCAs(); err != nil {
		t.Fatal(err)
	}
}

func TestPublicKeyIsServed(t *testing.T) {
	rec := httptest.NewRecorder()
	tesla.PublicKey(rec, httptest.NewRequest(http.MethodGet, tesla.PublicKeyPath, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "BEGIN PUBLIC KEY") {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "PRIVATE") {
		t.Fatal("a private key is embedded")
	}
}

const token = "0123456789abcdef0123456789abcdef-test"

func TestPipeRefusals(t *testing.T) {
	store, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, tc := range []struct {
		name, tok, auth string
		want            int
	}{
		{"disabled without a token", "", "Bearer " + token, http.StatusNotFound},
		{"no credentials", token, "", http.StatusUnauthorized},
		{"wrong token", token, "Bearer " + token + "x", http.StatusUnauthorized},
		{"not bearer", token, "Basic " + token, http.StatusUnauthorized},
	} {
		h := &tesla.PipeHandler{Store: store, Token: tc.tok}
		req := httptest.NewRequest(http.MethodPost, "/v1/pipe/car", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}

// TestReplicaFollowsTheCar is the Mac's side in miniature: a sqlpipe
// replica converges over the pipe, then a long poll carries the next fact.
func TestReplicaFollowsTheCar(t *testing.T) {
	store, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Record(testVIN, 1000, 1000, []tesla.Signal{{"Soc", "float", "80"}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&tesla.PipeHandler{Store: store, Token: token, Wait: 2 * time.Second})
	defer srv.Close()

	db, err := sqlpipe.OpenDatabase(filepath.Join(t.TempDir(), "replica.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rep, err := sqlpipe.NewReplica(db, sqlpipe.ReplicaConfig{SchemaPolicy: sqlpipe.SchemaAdopt})
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Close()

	exchange := func(out []sqlpipe.Message) []sqlpipe.Message {
		t.Helper()
		body := binary.LittleEndian.AppendUint32(nil, uint32(len(out)))
		for _, m := range out {
			body = append(body, sqlpipe.Serialize(m)...)
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("pipe: %d %s", resp.StatusCode, raw)
		}
		n := binary.LittleEndian.Uint32(raw)
		raw = raw[4:]
		var in []sqlpipe.Message
		for range n {
			size := int(binary.LittleEndian.Uint32(raw)) + 4
			m, err := sqlpipe.Deserialize(raw[:size])
			if err != nil {
				t.Fatal(err)
			}
			in = append(in, m)
			raw = raw[size:]
		}
		return in
	}
	soc := func() string {
		res, err := db.Query("SELECT value FROM signal WHERE vin = ? AND field = 'Soc'", testVIN)
		if err != nil || len(res.Rows) == 0 {
			return ""
		}
		s, _ := res.Rows[0][0].(string)
		return s
	}

	hello, err := rep.Converge()
	if err != nil {
		t.Fatal(err)
	}
	out := []sqlpipe.Message{hello.Msg}
	for range 10 {
		in := exchange(out)
		res, err := rep.HandleMessages(in)
		if err != nil {
			t.Fatal(err)
		}
		out = out[:0]
		for _, m := range res.Messages {
			out = append(out, m.Msg)
		}
		if rep.State() == sqlpipe.ReplicaLive && len(out) == 0 {
			break
		}
	}
	if rep.State() != sqlpipe.ReplicaLive || soc() != "80" {
		t.Fatalf("replica state %v, Soc %q", rep.State(), soc())
	}

	// The long poll answers when the car's next fact lands.
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = store.Record(testVIN, 2000, 2000, []tesla.Signal{{"Soc", "float", "79"}})
	}()
	start := time.Now()
	in := exchange(nil)
	if _, err := rep.HandleMessages(in); err != nil {
		t.Fatal(err)
	}
	if soc() != "79" {
		t.Fatalf("Soc %q after the long poll (%v)", soc(), time.Since(start))
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("long poll took %v; it should answer on the change", time.Since(start))
	}
}

// Unauthenticated connections are bounded and time out: a flood of silent
// TCP connections holds at most MaxPending places, each for the handshake
// limit, and a car gets in once they are gone.
func TestSilentConnectionsAreBoundedAndTimeOut(t *testing.T) {
	r := newRigWith(t, func(tel *tesla.Telemetry) {
		tel.MaxPending = 3
		tel.HandshakeTimeout = 700 * time.Millisecond
	}, testVIN)
	var idle []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
	}
	defer func() {
		for _, c := range idle {
			c.Close()
		}
	}()
	time.Sleep(100 * time.Millisecond) // let the server accept all three
	car := leaf(t, r.carCA, r.carKey, testVIN, x509.ExtKeyUsageClientAuth, nil)
	start := time.Now()
	// While the three silent ones hold the places the car's handshake
	// cannot start: it only gets in after they time out.
	d := websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: r.serverCA, Certificates: []tls.Certificate{car}}, HandshakeTimeout: 200 * time.Millisecond}
	if ws, _, err := d.Dial("wss://"+r.addr+"/", nil); err == nil {
		ws.Close()
		t.Fatal("a fourth connection was served while three silent ones held every place")
	}
	var ws *websocket.Conn
	var err error
	for time.Since(start) < 5*time.Second {
		if ws, _, err = r.dial(t, &car); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("the car never got in after the silent connections timed out: %v", err)
	}
	ws.Close()
	if time.Since(start) < 500*time.Millisecond {
		t.Fatalf("the car got in after %v, before the silent connections' handshake limit", time.Since(start))
	}
	// And the server closed the silent ones itself.
	_ = idle[0].SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := idle[0].Read(make([]byte, 1)); err == nil {
		t.Fatal("a silent connection was left open")
	}
}

func TestLoggingIsRateLimited(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	l := &tesla.RateLog{Every: 200 * time.Millisecond, Burst: 3, Out: func(f string, a ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(f, a...))
		mu.Unlock()
	}}
	for i := range 100 {
		l.Printf("handshake failed %d", i)
	}
	mu.Lock()
	n := len(lines)
	mu.Unlock()
	if n != 3 {
		t.Fatalf("%d lines in one window, want 3", n)
	}
	time.Sleep(250 * time.Millisecond)
	l.Printf("later")
	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 5 || !strings.Contains(lines[3], "97 more") || lines[4] != "later" {
		t.Fatalf("lines = %q", lines)
	}
}

// A field number this build does not know is skipped, not stored under its
// number; text out of bounds is not stored either.
func TestUnknownFieldNumbersAreSkipped(t *testing.T) {
	str := func(s string) *protos.Value { return &protos.Value{Value: &protos.Value_StringValue{StringValue: s}} }
	got := tesla.Signals(&protos.Payload{Data: []*protos.Datum{
		datum(protos.Field_VehicleName, str("Rosie")),
		datum(protos.Field(987654), str("junk")),
		datum(protos.Field(-1), str("junk")),
	}})
	if len(got) != 1 || got[0].Field != "VehicleName" {
		t.Fatalf("signals = %+v", got)
	}
	store, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	err = store.Record(testVIN, 1, 1, []tesla.Signal{
		{"Soc", "float", "80"},
		{"987654", "string", "x"},
		{"Gear", "string", strings.Repeat("x", 5000)},
		{"Gear2", "who-knows", "x"},
		{"Bad Name", "string", "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	held, _ := store.Signals(testVIN)
	if len(held) != 2 {
		t.Fatalf("held %v", held)
	}
	if _, ok := held["Soc"]; !ok {
		t.Fatalf("held %v", held)
	}
}

// A car that reconnects before its old socket times out stays connected
// when the old one closes; a record marks it connected whatever the order.
func TestOverlappingConnectionsKeepTheCarConnected(t *testing.T) {
	r := newRig(t, testVIN)
	car := leaf(t, r.carCA, r.carKey, testVIN, x509.ExtKeyUsageClientAuth, nil)
	old, _, err := r.dial(t, &car)
	if err != nil {
		t.Fatal(err)
	}
	fresh, _, err := r.dial(t, &car)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	waitConnected := func(want bool) {
		t.Helper()
		var got bool
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got, _ = r.store.IsConnected(testVIN); got == want {
				return
			}
		}
		t.Fatalf("connected = %v, want %v", got, want)
	}
	waitConnected(true)
	old.Close()
	time.Sleep(300 * time.Millisecond) // the server notices the close
	waitConnected(true)
	fresh.Close()
	waitConnected(false)

	// Record alone puts it back, so a record is never from a car shown gone.
	if err := r.store.Record(testVIN, 5, 5, []tesla.Signal{{"Soc", "float", "1"}}); err != nil {
		t.Fatal(err)
	}
	waitConnected(true)
}

// One car holds at most three sockets, and a car that connects again at
// that bound gets its place: its oldest socket is closed, not the new one
// refused (an old socket gone silent behind a NAT must not lock it out).
func TestOneCarCannotTakeEveryPlace(t *testing.T) {
	r := newRig(t, testVIN)
	car := leaf(t, r.carCA, r.carKey, testVIN, x509.ExtKeyUsageClientAuth, nil)
	var open []*websocket.Conn
	defer func() {
		for _, c := range open {
			c.Close()
		}
	}()
	for i := range 6 {
		ws, resp, err := r.dial(t, &car)
		if err != nil {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			t.Fatalf("connection %d refused (%d): a car at its bound should evict its oldest socket", i+1, code)
		}
		open = append(open, ws)
	}
	closed := func(ws *websocket.Conn) bool {
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err := ws.ReadMessage()
		var ne net.Error
		return err != nil && !(errors.As(err, &ne) && ne.Timeout())
	}
	for i, ws := range open[:3] {
		if !closed(ws) {
			t.Fatalf("old socket %d is still open", i+1)
		}
	}
	for i, ws := range open[3:] {
		_ = ws.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, _, err := ws.ReadMessage()
		var ne net.Error
		if !(errors.As(err, &ne) && ne.Timeout()) {
			t.Fatalf("new socket %d was closed: %v", i+4, err)
		}
	}
	if ok, _ := r.store.IsConnected(testVIN); !ok {
		t.Fatal("the car shows disconnected while its newest sockets are open")
	}
}

// car.db has one queue of changes: a second follower is refused, visibly,
// while another holds the feed or has just had it; the same follower is
// not, and neither is another once the lease runs out.
func TestASecondFollowerIsRefused(t *testing.T) {
	store, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h := &tesla.PipeHandler{Store: store, Token: token, Wait: 400 * time.Millisecond, Lease: 300 * time.Millisecond}
	post := func(follower string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/pipe/car", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if follower != "" {
			req.Header.Set(tesla.FollowerHeader, follower)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	first := make(chan int, 1)
	go func() { first <- post("mac-1") }() // a long poll, 400 ms
	time.Sleep(100 * time.Millisecond)
	if got := post("stranger"); got != http.StatusConflict {
		t.Fatalf("a second follower mid-poll got %d, want 409", got)
	}
	if got := <-first; got != http.StatusOK {
		t.Fatalf("the first follower got %d", got)
	}
	if got := post("stranger"); got != http.StatusConflict {
		t.Fatalf("a second follower just after the first got %d, want 409", got)
	}
	// The holder asks again at once, as the Mac does: served.
	if got := post("mac-1"); got != http.StatusOK {
		t.Fatalf("the same follower got %d", got)
	}
	time.Sleep(350 * time.Millisecond)
	if got := post("stranger"); got != http.StatusOK {
		t.Fatalf("a follower after the lease got %d", got)
	}
}

// Behind Fly's proxy_proto handler the listener sees each client's true
// address: one address is held to its bound and closed at once beyond it,
// another address still gets in, and a connection with no PROXY header is
// refused. A car then completes its handshake as before.
func TestProxyProtocolBoundsEachAddress(t *testing.T) {
	r := newRigWith(t, func(tel *tesla.Telemetry) {
		tel.ProxyProtocol = true
		tel.HandshakeTimeout = 5 * time.Second
	}, testVIN)
	header := func(src string) []byte {
		h := proxyproto.HeaderProxyFromAddrs(2, &net.TCPAddr{IP: net.ParseIP(src), Port: 40000}, &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 4443})
		b, err := h.Format()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// open sends a header and nothing more, then reports whether the
	// server closed the connection within a short wait.
	open := func(src string, withHeader bool) (net.Conn, bool) {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if withHeader {
			if _, err := c.Write(header(src)); err != nil {
				t.Fatal(err)
			}
		}
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err = c.Read(make([]byte, 1))
		var ne net.Error
		return c, !(errors.As(err, &ne) && ne.Timeout())
	}
	for i := range 6 {
		if _, closed := open("203.0.113.5", true); closed {
			t.Fatalf("connection %d from one address was closed under its bound", i+1)
		}
	}
	if _, closed := open("203.0.113.5", true); !closed {
		t.Fatal("a seventh connection from one address was kept")
	}
	if _, closed := open("203.0.113.6", true); closed {
		t.Fatal("another address was shut out")
	}

	// A car with a header completes its mutual TLS and websocket.
	car := leaf(t, r.carCA, r.carKey, testVIN, x509.ExtKeyUsageClientAuth, nil)
	d := websocket.Dialer{
		TLSClientConfig: &tls.Config{RootCAs: r.serverCA, Certificates: []tls.Certificate{car}},
		NetDial: func(network, addr string) (net.Conn, error) {
			c, err := net.Dial(network, addr)
			if err == nil {
				_, err = c.Write(header("198.51.100.7"))
			}
			return c, err
		},
		HandshakeTimeout: 5 * time.Second,
	}
	ws, _, err := d.Dial("wss://"+r.addr+"/", nil)
	if err != nil {
		t.Fatalf("a car behind the proxy could not connect: %v", err)
	}
	ws.Close()
	// No header at all: not served (Fly always sends one).
	plain := websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: r.serverCA, Certificates: []tls.Certificate{car}}, HandshakeTimeout: 5 * time.Second}
	if ws, _, err := plain.Dial("wss://"+r.addr+"/", nil); err == nil {
		ws.Close()
		t.Fatal("a connection with no PROXY header was served")
	}
}

// proxyHeader is a PROXY protocol header claiming src as the client.
func proxyHeader(t *testing.T, version byte, src string) []byte {
	t.Helper()
	ip := net.ParseIP(src)
	dst := net.ParseIP("2001:db8::ffff")
	if ip.To4() != nil {
		dst = net.ParseIP("10.0.0.1")
	}
	h := proxyproto.HeaderProxyFromAddrs(version, &net.TCPAddr{IP: ip, Port: 40000}, &net.TCPAddr{IP: dst, Port: 4443})
	b, err := h.Format()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// closedSoon says whether the server closed c within a short wait of
// receiving what was written (a held-open connection times out instead).
func closedSoon(t *testing.T, addr string, write []byte) bool {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if len(write) > 0 {
		_, _ = c.Write(write)
	}
	_ = c.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	_, err = c.Read(make([]byte, 1))
	var ne net.Error
	return !(errors.As(err, &ne) && ne.Timeout())
}

// With the PROXY protocol on, a connection that does not open with a header
// is never served: it is not left to be read as TLS, whatever it sends.
func TestNoProxyHeaderIsRefused(t *testing.T) {
	r := newRigWith(t, func(tel *tesla.Telemetry) {
		tel.ProxyProtocol = true
		tel.HandshakeTimeout = 5 * time.Second
	}, testVIN)
	// The start of a TLS ClientHello, as a car or scanner would send it.
	if !closedSoon(t, r.addr, []byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x00, 0x00, 0x01, 0x00, 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x', 'x'}) {
		t.Error("a connection with no PROXY header was kept")
	}
	if !closedSoon(t, r.addr, []byte("GET / HTTP/1.0\r\n\r\n")) {
		t.Error("plain HTTP with no PROXY header was kept")
	}
}

// Only a v2 header is accepted: the config says v2, and the text form is
// the easier one to hand-write.
func TestProxyV1HeaderIsRefused(t *testing.T) {
	r := newRigWith(t, func(tel *tesla.Telemetry) { tel.ProxyProtocol = true }, testVIN)
	if !closedSoon(t, r.addr, []byte("PROXY TCP4 203.0.113.5 10.0.0.1 40000 4443\r\n")) {
		t.Error("a v1 PROXY header was accepted")
	}
	// And a v2 header from the same peer is kept (held open, waiting for TLS).
	if closedSoon(t, r.addr, proxyHeader(t, 2, "203.0.113.5")) {
		t.Error("a v2 PROXY header was refused")
	}
}

// A PROXY header is believed only from the peers named: anyone else who
// can reach the port, claiming any address, is dropped.
func TestProxyHeaderFromAStrangerIsDropped(t *testing.T) {
	// The test client connects from loopback, which is not in this list.
	r := newRigWith(t, func(tel *tesla.Telemetry) {
		tel.ProxyProtocol = true
		tel.ProxyPeers = []string{"203.0.113.0/24", "2001:db8::/32", "198.51.100.9"}
	}, testVIN)
	if !closedSoon(t, r.addr, proxyHeader(t, 2, "198.51.100.77")) {
		t.Error("a PROXY header from a peer outside the list was believed")
	}
	if !closedSoon(t, r.addr, nil) {
		t.Error("a headerless connection from a peer outside the list was kept")
	}
}

// The line for a dropped stranger names the peer, so Fly's proxy source can
// be read off the log if it ever lands outside the default peers.
func TestDroppedPeerIsLoggedWithItsAddress(t *testing.T) {
	var buf lockedBuf
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	r := newRigWith(t, func(tel *tesla.Telemetry) {
		tel.ProxyProtocol = true
		tel.ProxyPeers = []string{"203.0.113.0/24"}
	}, testVIN)
	if !closedSoon(t, r.addr, nil) {
		t.Fatal("a connection from outside the peers was kept")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), "dropped a connection from 127.0.0.1, outside the PROXY peers") {
		if time.Now().After(deadline) {
			t.Fatalf("no line naming the peer; log: %q", buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAcceptedPeerIsLoggedOnce(t *testing.T) {
	var buf lockedBuf
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	r := newRigWith(t, func(tel *tesla.Telemetry) { tel.ProxyProtocol = true }, testVIN)
	for i := 0; i < 3; i++ {
		closedSoon(t, r.addr, proxyHeader(t, 2, "203.0.113.5"))
	}
	if n := strings.Count(buf.String(), "PROXY peer 127.0.0.1 accepted"); n != 1 {
		t.Errorf("accepted peer logged %d times, want once; log: %q", n, buf.String())
	}
}

func TestModeNamesTheConfiguredPeers(t *testing.T) {
	def := (&tesla.Telemetry{ProxyProtocol: true}).Mode()
	set := (&tesla.Telemetry{ProxyProtocol: true, ProxyPeers: []string{"172.19.0.0/16", "198.51.100.9"}}).Mode()
	if !strings.Contains(def, "Fly's proxy range and loopback only (default)") || !strings.Contains(set, "172.19.0.0/16, 198.51.100.9") {
		t.Errorf("modes: %q / %q", def, set)
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func TestProxyPeersMustParse(t *testing.T) {
	tel := &tesla.Telemetry{ProxyProtocol: true, ProxyPeers: []string{"not-an-address"}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := tel.Serve(context.Background(), ln); err == nil {
		t.Error("a bad ProxyPeers entry was accepted")
	}
}

// One IPv6 host owns a /64, so the bound is per /64: addresses within it
// share one allowance, and a different /64 has its own.
func TestIPv6IsBoundPerSlash64(t *testing.T) {
	r := newRigWith(t, func(tel *tesla.Telemetry) {
		tel.ProxyProtocol = true
		tel.HandshakeTimeout = 5 * time.Second
	}, testVIN)
	open := func(src string) bool {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.Write(proxyHeader(t, 2, src)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err = c.Read(make([]byte, 1))
		var ne net.Error
		return !(errors.As(err, &ne) && ne.Timeout()) // true: closed
	}
	for i := range 6 {
		if open(fmt.Sprintf("2001:db8:1:2::%x", i+1)) { // six addresses, one /64
			t.Fatalf("connection %d in one /64 was closed under the bound", i+1)
		}
	}
	if !open("2001:db8:1:2:aaaa::1") {
		t.Error("a seventh connection in one /64, from a new address, was kept")
	}
	if open("2001:db8:1:3::1") {
		t.Error("a different /64 was shut out")
	}
	if open("203.0.113.9") {
		t.Error("an IPv4 address was shut out by the IPv6 bound")
	}
}

func TestModeNamesTheProxyProtocolState(t *testing.T) {
	on := (&tesla.Telemetry{ProxyProtocol: true}).Mode()
	off := (&tesla.Telemetry{}).Mode()
	if !strings.Contains(on, "REQUIRED") || !strings.Contains(off, "OFF") {
		t.Errorf("modes %q / %q do not say what they are", on, off)
	}
}

// The server wraps every route in a short read deadline; the real car pipe's
// long poll must still answer once its wait is over. Measured on go1.27.4: a
// request that carries a body survives a leftover deadline, but one without
// a body (a zero-length POST) is cancelled by it, so the pipe clears the
// deadline after reading the batch. Both shapes are checked.
func TestCarPipeLongPollSurvivesTheServerReadDeadline(t *testing.T) {
	store, err := tesla.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wait := 2500 * time.Millisecond
	pipe := &tesla.PipeHandler{Store: store, Token: token, Wait: wait}
	srv := httptest.NewServer(readlimit.Wrap(pipe, 500*time.Millisecond))
	defer srv.Close()

	for name, body := range map[string][]byte{
		"empty batch (4-byte count)": binary.LittleEndian.AppendUint32(nil, 0),
		"no body":                    nil,
	} {
		t.Run(name, func(t *testing.T) {
			// Nothing to say either way, so the pipe holds the request open.
			req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			start := time.Now()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("long poll broken by the read deadline: %v", err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 || len(raw) != 4 {
				t.Fatalf("status %d, %d bytes", resp.StatusCode, len(raw))
			}
			if since := time.Since(start); since < wait-200*time.Millisecond {
				t.Fatalf("answered after %v, before the %v wait", since, wait)
			}
		})
	}
}
