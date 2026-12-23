// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tesla

import (
	_ "embed"
	"net/http"
)

// PublicKeyPath is where Tesla looks for an app's command-signing public
// key, on the domain registered as the app's origin.
const PublicKeyPath = "/.well-known/appspecific/com.tesla.3p.public-key.pem"

// publicKey is the Fleet API app's public key (prime256v1). Its private
// half lives only in the owner's macOS login keychain (service
// com.tesla.auth, account vehicleCommandKey.jevons-fleet), where Tesla's
// tesla-keygen put it.
//
//go:embed com.tesla.3p.public-key.pem
var publicKey []byte

// PublicKey serves the key file.
func PublicKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(publicKey)
}
