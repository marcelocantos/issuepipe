// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command tesla-secrets makes and moves the secrets of the Tesla telemetry
// path without ever printing one or writing one to a file. It runs on the
// owner's Mac; the macOS login keychain is the source of truth.
//
//	tesla-secrets gen -host issuepipe.fly.dev -host tesla.example.com -ca ca.pem
//	    Makes the telemetry server's CA and certificate (P-256) and the car
//	    pipe token, stores the server key, certificate and token in the
//	    keychain, and writes only the CA certificate (public; it goes in the
//	    car's fleet_telemetry_config) to -ca. The CA key is discarded:
//	    rotating means a new CA and a new car config. Refuses to overwrite.
//	tesla-secrets vins
//	    Reads the allowed VINs (comma separated) from standard input into
//	    the keychain.
//	tesla-secrets stage -app issuepipe
//	    Pipes TESLA_TELEMETRY_CERT, TESLA_TELEMETRY_KEY, TESLA_VINS and
//	    JEVONS_CAR_TOKEN from the keychain into `fly secrets import --stage`
//	    (applied by the next deploy). Nothing reaches a terminal.
//
// Keychain items (service / account):
//
//	com.marcelocantos.issuepipe.tesla / telemetry-key   server key, PEM, base64
//	com.marcelocantos.issuepipe.tesla / telemetry-cert  server cert + CA, PEM, base64
//	com.marcelocantos.issuepipe.tesla / vins            allowed VINs
//	com.canticode.jevons.tesla        / car-pipe        bearer token (Jevons reads it)
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	issuepipeService = "com.marcelocantos.issuepipe.tesla"
	jevonsService    = "com.canticode.jevons.tesla"
	security         = "/usr/bin/security"
)

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: tesla-secrets gen|vins|stage [flags]"))
	}
	var err error
	switch os.Args[1] {
	case "gen":
		err = gen(os.Args[2:])
	case "vins":
		err = vins()
	case "stage":
		err = stage(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "tesla-secrets:", err)
	os.Exit(1)
}

type hosts []string

func (h *hosts) String() string     { return strings.Join(*h, ",") }
func (h *hosts) Set(v string) error { *h = append(*h, v); return nil }

func gen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	var names hosts
	fs.Var(&names, "host", "DNS name the car connects to (repeatable)")
	caPath := fs.String("ca", "", "where to write the CA certificate (public)")
	_ = fs.Parse(args)
	if len(names) == 0 || *caPath == "" {
		return errors.New("gen needs -host and -ca")
	}
	for _, item := range [][2]string{{issuepipeService, "telemetry-key"}, {issuepipeService, "telemetry-cert"}, {jevonsService, "car-pipe"}} {
		if _, err := load(item[0], item[1]); err == nil {
			return fmt.Errorf("%s / %s already exists; delete it first to rotate", item[0], item[1])
		}
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "issuepipe telemetry CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		IsCA:                  true,
		MaxPathLenZero:        true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	ca, _ := x509.ParseCertificate(caDER)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(5, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	if err := store(issuepipeService, "telemetry-key", base64.StdEncoding.EncodeToString(keyPEM)); err != nil {
		return err
	}
	if err := store(issuepipeService, "telemetry-cert", base64.StdEncoding.EncodeToString(chain)); err != nil {
		return err
	}
	if err := store(jevonsService, "car-pipe", hex.EncodeToString(tok)); err != nil {
		return err
	}
	if err := os.WriteFile(*caPath, caPEM, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "stored the telemetry key, certificate (%s) and car pipe token; CA certificate in %s\n",
		strings.Join(names, ", "), *caPath)
	return nil
}

var vinPattern = regexp.MustCompile(`^[A-HJ-NPR-Z0-9]{17}$`)

func vins() error {
	in, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
	if err != nil {
		return err
	}
	var list []string
	for _, v := range strings.Split(strings.TrimSpace(string(in)), ",") {
		v = strings.ToUpper(strings.TrimSpace(v))
		if !vinPattern.MatchString(v) {
			return errors.New("that is not a list of 17-character VINs")
		}
		list = append(list, v)
	}
	if err := store(issuepipeService, "vins", strings.Join(list, ",")); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "stored %d VIN(s)\n", len(list))
	return nil
}

func stage(args []string) error {
	fs := flag.NewFlagSet("stage", flag.ExitOnError)
	app := fs.String("app", "issuepipe", "Fly app")
	_ = fs.Parse(args)
	var lines bytes.Buffer
	for _, s := range []struct{ name, service, account string }{
		{"TESLA_TELEMETRY_CERT", issuepipeService, "telemetry-cert"},
		{"TESLA_TELEMETRY_KEY", issuepipeService, "telemetry-key"},
		{"TESLA_VINS", issuepipeService, "vins"},
		{"JEVONS_CAR_TOKEN", jevonsService, "car-pipe"},
	} {
		v, err := load(s.service, s.account)
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		if strings.HasPrefix(s.name, "TESLA_TELEMETRY_") {
			raw, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return fmt.Errorf("%s: %w", s.name, err)
			}
			// fly secrets import takes multi-line values in triple quotes.
			fmt.Fprintf(&lines, "%s=\"\"\"\n%s\"\"\"\n", s.name, raw)
			continue
		}
		fmt.Fprintf(&lines, "%s=%s\n", s.name, v)
	}
	cmd := exec.Command("fly", "secrets", "import", "--stage", "-a", *app)
	cmd.Stdin = &lines
	cmd.Stdout = io.Discard // fly echoes nothing secret, but keep it quiet
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

// store writes through `security -i` so the secret is on standard input,
// never in an argument list another process could read. Values are
// base64, hex or VIN lists: no quoting can break out of the command.
func store(service, account, secret string) error {
	if strings.ContainsAny(secret, "\"\\\n ") {
		return errors.New("refusing to store a value that needs quoting")
	}
	cmd := exec.Command(security, "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -s %q -a %q -l %q -w %q\n", service, account, service, secret))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		return fmt.Errorf("keychain write %s / %s failed", service, account)
	}
	if got, err := load(service, account); err != nil || got != secret {
		return fmt.Errorf("keychain %s / %s did not read back", service, account)
	}
	return nil
}

func load(service, account string) (string, error) {
	out, err := exec.Command(security, "find-generic-password", "-s", service, "-a", account, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("no keychain item %s / %s", service, account)
	}
	return strings.TrimSpace(string(out)), nil
}
