// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// Config is process configuration loaded from the environment.
type Config struct {
	// ListenAddr is the HTTP bind address (default :8080).
	ListenAddr string
	// DataDir holds per-repo SQLite Master files.
	DataDir string
	// WebhookSecret is the GitHub App webhook HMAC secret.
	WebhookSecret string
	// BackfillOnStart runs GitHub issue list poll after open (default true
	// when a token path is configured; false in tests).
	BackfillOnStart bool
	// GitHubToken is an optional PAT/installation token for backfill.
	// Production should use App installation tokens (T32); this is v0.
	GitHubToken string
	// GitHubAPI is the API base URL (default https://api.github.com).
	GitHubAPI string

	// Tesla Fleet Telemetry (docs/tesla.md). The listener runs only when
	// TeslaCertPEM and TeslaKeyPEM are both set.
	//
	// TeslaTelemetryAddr is the raw TCP bind for the car's mutual TLS
	// (default :8443). Fly passes it through untouched: no tls handler.
	TeslaTelemetryAddr string
	// TeslaProxyProto ("v2" or empty, TESLA_TELEMETRY_PROXY_PROTO) says
	// Fly's proxy sends a PROXY protocol v2 header on the telemetry port.
	// It must match fly.toml's handlers for that port.
	TeslaProxyProto bool
	// TeslaProxyPeers (TESLA_TELEMETRY_PROXY_PEERS, comma-separated CIDR
	// ranges or addresses) are the peers a PROXY header is believed from.
	// Empty keeps the default: private, loopback and link-local space.
	TeslaProxyPeers []string
	// TeslaCertPEM and TeslaKeyPEM are the telemetry server's certificate
	// (with its CA chain) and private key, both PEM. Fly secrets.
	TeslaCertPEM string
	TeslaKeyPEM  string
	// TeslaVINs is the allowlist of cars, comma separated. A Fly secret:
	// the VINs never go in this public repository.
	TeslaVINs []string
	// CarPipeToken is the bearer secret the owner's Mac presents on
	// POST /v1/pipe/car. Empty disables that endpoint. A Fly secret.
	CarPipeToken string
	// TeslaProblems are the reasons part of the Tesla path was switched
	// off because its settings were wrong. A Tesla misconfiguration never
	// stops the GitHub webhook service: the caller logs each of these
	// loudly and carries on.
	TeslaProblems []string
}

// FromEnv loads Config from environment variables.
func FromEnv() (Config, error) {
	c := Config{
		ListenAddr:      envOr("LISTEN_ADDR", ":8080"),
		DataDir:         envOr("DATA_DIR", "/data"),
		WebhookSecret:   os.Getenv("GITHUB_WEBHOOK_SECRET"),
		GitHubToken:     os.Getenv("GITHUB_TOKEN"),
		GitHubAPI:       envOr("GITHUB_API", "https://api.github.com"),
		BackfillOnStart: true,

		TeslaTelemetryAddr: envOr("TESLA_TELEMETRY_ADDR", ":8443"),
		TeslaCertPEM:       os.Getenv("TESLA_TELEMETRY_CERT"),
		TeslaKeyPEM:        os.Getenv("TESLA_TELEMETRY_KEY"),
		CarPipeToken:       os.Getenv("JEVONS_CAR_TOKEN"),
	}
	switch v := os.Getenv("TESLA_TELEMETRY_PROXY_PROTO"); v {
	case "":
	case "v2":
		c.TeslaProxyProto = true
	default:
		c.TeslaProblems = append(c.TeslaProblems, "TESLA_TELEMETRY_PROXY_PROTO must be v2 or empty: the telemetry listener is off")
		c.TeslaCertPEM, c.TeslaKeyPEM = "", ""
	}
	for _, p := range strings.Split(os.Getenv("TESLA_TELEMETRY_PROXY_PEERS"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			c.TeslaProxyPeers = append(c.TeslaProxyPeers, p)
		}
	}
	if len(c.TeslaProxyPeers) > 0 {
		for _, p := range c.TeslaProxyPeers {
			if !validPeer(p) {
				c.TeslaProblems = append(c.TeslaProblems, fmt.Sprintf("TESLA_TELEMETRY_PROXY_PEERS entry %q is not an address or CIDR range: the telemetry listener is off", p))
				c.TeslaCertPEM, c.TeslaKeyPEM = "", ""
				break
			}
		}
		if !c.TeslaProxyProto {
			c.TeslaProblems = append(c.TeslaProblems, "TESLA_TELEMETRY_PROXY_PEERS is set without TESLA_TELEMETRY_PROXY_PROTO=v2: it is ignored")
			c.TeslaProxyPeers = nil
		}
	}
	for _, vin := range strings.Split(os.Getenv("TESLA_VINS"), ",") {
		if vin = strings.TrimSpace(vin); vin != "" {
			c.TeslaVINs = append(c.TeslaVINs, vin)
		}
	}
	// A wrong Tesla setting switches that part off and says so; it is not an
	// error, so the webhook service this process exists for still starts.
	if (c.TeslaCertPEM == "") != (c.TeslaKeyPEM == "") {
		c.TeslaProblems = append(c.TeslaProblems, "TESLA_TELEMETRY_CERT and TESLA_TELEMETRY_KEY must be set together: the telemetry listener is off")
		c.TeslaCertPEM, c.TeslaKeyPEM = "", ""
	}
	if c.TeslaCertPEM != "" && len(c.TeslaVINs) == 0 {
		c.TeslaProblems = append(c.TeslaProblems, "TESLA_VINS is required when the telemetry listener is configured: the telemetry listener is off")
		c.TeslaCertPEM, c.TeslaKeyPEM = "", ""
	}
	if c.CarPipeToken != "" && len(c.CarPipeToken) < 32 {
		c.TeslaProblems = append(c.TeslaProblems, "JEVONS_CAR_TOKEN must be at least 32 characters: POST /v1/pipe/car is off")
		c.CarPipeToken = ""
	}
	if v := os.Getenv("BACKFILL_ON_START"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("BACKFILL_ON_START: %w", err)
		}
		c.BackfillOnStart = b
	}
	if c.WebhookSecret == "" {
		return Config{}, fmt.Errorf("GITHUB_WEBHOOK_SECRET is required")
	}
	return c, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// validPeer reports whether p is an IP address or a CIDR range.
func validPeer(p string) bool {
	if net.ParseIP(p) != nil {
		return true
	}
	_, _, err := net.ParseCIDR(p)
	return err == nil
}
