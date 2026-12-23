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
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/marcelocantos/issuepipe/internal/tesla"
	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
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

func newRig(t *testing.T, allowed ...string) *rig {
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
