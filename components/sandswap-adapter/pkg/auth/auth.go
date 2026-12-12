// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package auth verifies execd access tokens the same way the server mints
// them, and extracts the Sandswap sandbox identity from request paths.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"
)

// SandboxIDPrefix marks OpenSandbox ids that address a Sandswap SandFS.
const SandboxIDPrefix = "ssw-"

var (
	sandboxIDPattern = regexp.MustCompile(`^ssw-sandfs-[a-z0-9]{1,32}$`)

	keyIDPattern = regexp.MustCompile(`^[0-9a-zA-Z_-]{1,16}$`)

	reloadInterval = 2 * time.Second
)

// SandfsID returns the SandFS id behind a sandbox id, or an error for any
// other shape. The value is interpolated into gateway paths, so the strict
// check is also what keeps it from becoming a traversal surface.
func SandfsID(sandboxID string) (string, error) {
	if !sandboxIDPattern.MatchString(sandboxID) {
		return "", fmt.Errorf("%q is not a sandswap sandbox id", sandboxID)
	}
	return sandboxID[len(SandboxIDPrefix):], nil
}

// Verifier checks X-EXECD-ACCESS-TOKEN against tokens derived from a key ring
// file shared with the server (execd.auth_signing_key_file):
//
//	{"active": "<kid>", "keys": {"<kid>": "<base64 master key>"}}
//
// The raw token is base64url(HMAC-SHA256(master, nonce)) with the sandbox id
// as nonce; every retained kid is accepted so rotation keeps old sandboxes valid.
type Verifier struct {
	path string

	mu        sync.Mutex
	keys      map[string][]byte
	loadedAt  time.Time
	lastCheck time.Time
}

// NewVerifier loads the key ring once; the file is re-read when it changes.
func NewVerifier(path string) (*Verifier, error) {
	if path == "" {
		return nil, errors.New("auth key ring path is empty")
	}
	v := &Verifier{path: path}
	if _, err := v.ring(time.Now()); err != nil {
		return nil, err
	}
	return v, nil
}

func (v *Verifier) ring(now time.Time) (map[string][]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys != nil && now.Sub(v.lastCheck) < reloadInterval {
		return v.keys, nil
	}
	v.lastCheck = now
	info, err := os.Stat(v.path)
	if err == nil && v.keys != nil && info.ModTime().Equal(v.loadedAt) {
		return v.keys, nil
	}
	raw, err := os.ReadFile(v.path)
	if err != nil {
		if v.keys != nil {
			return v.keys, nil // keep serving the last good ring on a transient read failure
		}
		return nil, fmt.Errorf("reading auth key ring: %w", err)
	}
	keys, err := parseRing(raw)
	if err != nil {
		if v.keys != nil {
			return v.keys, nil
		}
		return nil, err
	}
	v.keys, v.loadedAt = keys, info.ModTime()
	return v.keys, nil
}

func parseRing(raw []byte) (map[string][]byte, error) {
	var doc struct {
		Active string            `json:"active"`
		Keys   map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("auth key ring must be a JSON object: %w", err)
	}
	if !keyIDPattern.MatchString(doc.Active) || len(doc.Keys) == 0 {
		return nil, errors.New("auth key ring needs an 'active' kid and a non-empty 'keys' map")
	}
	keys := make(map[string][]byte, len(doc.Keys))
	for kid, encoded := range doc.Keys {
		if !keyIDPattern.MatchString(kid) {
			return nil, fmt.Errorf("auth key ring has an invalid key id %q", kid)
		}
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) < 32 {
			return nil, fmt.Errorf("auth key ring key %q must be base64 of at least 32 bytes", kid)
		}
		keys[kid] = key
	}
	if _, ok := keys[doc.Active]; !ok {
		return nil, fmt.Errorf("auth key ring active kid %q is not in 'keys'", doc.Active)
	}
	return keys, nil
}

// Verify reports whether presented is the token minted for sandboxID.
func (v *Verifier) Verify(sandboxID, presented string) bool {
	if presented == "" {
		return false
	}
	keys, err := v.ring(time.Now())
	if err != nil {
		return false
	}
	for _, key := range keys {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(sandboxID))
		expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		if hmac.Equal([]byte(expected), []byte(presented)) {
			return true
		}
	}
	return false
}
