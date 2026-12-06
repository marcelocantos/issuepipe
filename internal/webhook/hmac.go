// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook

import "github.com/marcelocantos/issuepipe/internal/ghsig"

// VerifySignature checks GitHub's X-Hub-Signature-256 header against body
// using the webhook secret. Header form: "sha256=<hex>".
func VerifySignature(secret string, body []byte, header string) error {
	return ghsig.Verify(secret, body, header)
}

// SignBody produces an X-Hub-Signature-256 value for tests.
func SignBody(secret string, body []byte) string {
	return ghsig.Sign(secret, body)
}
