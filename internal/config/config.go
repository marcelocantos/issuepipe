// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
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
	for _, vin := range strings.Split(os.Getenv("TESLA_VINS"), ",") {
		if vin = strings.TrimSpace(vin); vin != "" {
			c.TeslaVINs = append(c.TeslaVINs, vin)
		}
	}
	if (c.TeslaCertPEM == "") != (c.TeslaKeyPEM == "") {
		return Config{}, fmt.Errorf("TESLA_TELEMETRY_CERT and TESLA_TELEMETRY_KEY must be set together")
	}
	if c.TeslaCertPEM != "" && len(c.TeslaVINs) == 0 {
		return Config{}, fmt.Errorf("TESLA_VINS is required when the telemetry listener is configured")
	}
	if c.CarPipeToken != "" && len(c.CarPipeToken) < 32 {
		return Config{}, fmt.Errorf("JEVONS_CAR_TOKEN must be at least 32 characters")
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
