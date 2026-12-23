// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func env(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range []string{"TESLA_TELEMETRY_CERT", "TESLA_TELEMETRY_KEY", "TESLA_VINS", "JEVONS_CAR_TOKEN", "TESLA_TELEMETRY_PROXY_PROTO"} {
		t.Setenv(k, "")
	}
	t.Setenv("GITHUB_WEBHOOK_SECRET", "sekrit")
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

// A wrong Tesla setting switches that part off and says so; it never
// stops the webhook service from starting.
func TestTeslaMisconfigurationDoesNotStopTheWebhooks(t *testing.T) {
	for name, tc := range map[string]struct {
		env        map[string]string
		problem    string
		listenerOn bool
		pipeOn     bool
	}{
		"cert without key": {map[string]string{"TESLA_TELEMETRY_CERT": "x", "TESLA_VINS": "V"}, "set together", false, false},
		"key without cert": {map[string]string{"TESLA_TELEMETRY_KEY": "x", "TESLA_VINS": "V"}, "set together", false, false},
		"no VINs":          {map[string]string{"TESLA_TELEMETRY_CERT": "x", "TESLA_TELEMETRY_KEY": "y"}, "TESLA_VINS", false, false},
		"short token":      {map[string]string{"JEVONS_CAR_TOKEN": "short"}, "32 characters", false, false},
		"proxy proto v1":   {map[string]string{"TESLA_TELEMETRY_CERT": "x", "TESLA_TELEMETRY_KEY": "y", "TESLA_VINS": "V", "TESLA_TELEMETRY_PROXY_PROTO": "v1"}, "v2 or empty", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			env(t, tc.env)
			c, err := FromEnv()
			if err != nil {
				t.Fatalf("a Tesla setting stopped the service: %v", err)
			}
			if len(c.TeslaProblems) != 1 || !strings.Contains(c.TeslaProblems[0], tc.problem) {
				t.Fatalf("problems = %q", c.TeslaProblems)
			}
			if (c.TeslaCertPEM != "") != tc.listenerOn || (c.CarPipeToken != "") != tc.pipeOn {
				t.Fatalf("listener %v, pipe %v after %q", c.TeslaCertPEM != "", c.CarPipeToken != "", c.TeslaProblems)
			}
		})
	}
}

func TestGoodTeslaSettingsStayOn(t *testing.T) {
	env(t, map[string]string{"TESLA_TELEMETRY_CERT": "c", "TESLA_TELEMETRY_KEY": "k", "TESLA_VINS": "A, B", "JEVONS_CAR_TOKEN": strings.Repeat("t", 32), "TESLA_TELEMETRY_PROXY_PROTO": "v2"})
	c, err := FromEnv()
	if err != nil || len(c.TeslaProblems) != 0 || c.TeslaCertPEM == "" || len(c.TeslaVINs) != 2 || c.CarPipeToken == "" || !c.TeslaProxyProto {
		t.Fatalf("%+v %v", c, err)
	}
}

// The webhook secret is the service's own: still required.
func TestWebhookSecretIsStillRequired(t *testing.T) {
	env(t, nil)
	t.Setenv("GITHUB_WEBHOOK_SECRET", "")
	if _, err := FromEnv(); err == nil {
		t.Fatal("no webhook secret was accepted")
	}
}
