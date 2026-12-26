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

// Package routescope verifies the tenant-scoped routing handle shared by the
// Fast Sandbox server adapter and ingress gateway.
package routescope

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	prefixV1       = "f1"
	prefixV2       = "f2"
	canonicalTagV1 = "opensandbox-fsb-route-v1"
	canonicalTagV2 = "opensandbox-fsb-route-v2"
	macBytes       = 16
	maxExpiresLen  = 13
)

var (
	ErrInvalidScope  = errors.New("route scope: invalid")
	ErrUnauthorized  = errors.New("route scope: unauthorized")
	ErrAccessExpired = errors.New("route scope: access expired")
)

type Scope struct {
	Namespace    string
	SandboxID    string
	Port         int
	ExpiresB36   string
	SignedAccess bool
}

type Verifier struct {
	Keys map[string][]byte
	Now  func() time.Time
}

func IsToken(value string) bool {
	return strings.HasPrefix(value, prefixV1+".") || strings.HasPrefix(value, prefixV2+".")
}

func (v *Verifier) Verify(token string) (Scope, error) {
	if v == nil || len(v.Keys) == 0 {
		return Scope{}, fmt.Errorf("%w: verifier is not configured", ErrUnauthorized)
	}
	parts := strings.Split(token, ".")
	switch {
	case len(parts) == 6 && parts[0] == prefixV1:
		return v.verifyV1(parts)
	case len(parts) == 7 && parts[0] == prefixV2:
		return v.verifyV2(parts)
	default:
		return Scope{}, fmt.Errorf("%w: malformed token", ErrInvalidScope)
	}
}

func (v *Verifier) verifyV1(parts []string) (Scope, error) {
	namespace, err := decodeIdentity("namespace", parts[1])
	if err != nil {
		return Scope{}, err
	}
	sandboxID, err := decodeIdentity("sandbox_id", parts[2])
	if err != nil {
		return Scope{}, err
	}
	port, err := parsePort(parts[3])
	if err != nil {
		return Scope{}, err
	}
	if err := v.verifyMAC(parts[4], parts[5], canonicalBytesV1(namespace, sandboxID, port)); err != nil {
		return Scope{}, err
	}
	return Scope{Namespace: namespace, SandboxID: sandboxID, Port: port}, nil
}

func (v *Verifier) verifyV2(parts []string) (Scope, error) {
	namespace, err := decodeIdentity("namespace", parts[1])
	if err != nil {
		return Scope{}, err
	}
	sandboxID, err := decodeIdentity("sandbox_id", parts[2])
	if err != nil {
		return Scope{}, err
	}
	port, err := parsePort(parts[3])
	if err != nil {
		return Scope{}, err
	}
	expiresB36 := parts[4]
	expiresSec, err := parseExpiresB36(expiresB36)
	if err != nil {
		return Scope{}, err
	}
	if err := v.verifyMAC(parts[5], parts[6], canonicalBytesV2(namespace, sandboxID, port, expiresB36)); err != nil {
		return Scope{}, err
	}
	nowFn := v.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowSec := nowFn().Unix()
	if nowSec < 0 || uint64(nowSec) > expiresSec {
		return Scope{}, ErrAccessExpired
	}
	return Scope{
		Namespace:    namespace,
		SandboxID:    sandboxID,
		Port:         port,
		ExpiresB36:   expiresB36,
		SignedAccess: true,
	}, nil
}

func (v *Verifier) verifyMAC(keyID, encodedMAC string, canonical []byte) error {
	if !validKeyID(keyID) {
		return fmt.Errorf("%w: invalid key_id", ErrInvalidScope)
	}
	wantMAC, err := base64.RawURLEncoding.DecodeString(encodedMAC)
	if err != nil || len(wantMAC) != macBytes || base64.RawURLEncoding.EncodeToString(wantMAC) != encodedMAC {
		return fmt.Errorf("%w: invalid mac", ErrInvalidScope)
	}
	key, ok := v.Keys[keyID]
	if !ok || len(key) == 0 {
		return fmt.Errorf("%w: unknown key_id", ErrUnauthorized)
	}
	h := hmac.New(sha256.New, key)
	_, _ = h.Write(canonical)
	gotMAC := h.Sum(nil)[:macBytes]
	if subtle.ConstantTimeCompare(gotMAC, wantMAC) != 1 {
		return fmt.Errorf("%w: mac mismatch", ErrUnauthorized)
	}
	return nil
}

func canonicalBytesV1(namespace, sandboxID string, port int) []byte {
	return []byte(fmt.Sprintf("%s\n%s\n%s\n%d\n", canonicalTagV1, namespace, sandboxID, port))
}

func canonicalBytesV2(namespace, sandboxID string, port int, expiresB36 string) []byte {
	return []byte(fmt.Sprintf("%s\n%s\n%s\n%d\n%s\n", canonicalTagV2, namespace, sandboxID, port, expiresB36))
}

func parseExpiresB36(value string) (uint64, error) {
	if value == "" || len(value) > maxExpiresLen {
		return 0, fmt.Errorf("%w: invalid expires", ErrInvalidScope)
	}
	for _, c := range value {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')) {
			return 0, fmt.Errorf("%w: invalid expires", ErrInvalidScope)
		}
	}
	if len(value) > 1 && value[0] == '0' {
		return 0, fmt.Errorf("%w: invalid expires", ErrInvalidScope)
	}
	sec, err := strconv.ParseUint(value, 36, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid expires", ErrInvalidScope)
	}
	return sec, nil
}

func decodeIdentity(name, encoded string) (string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) || base64.RawURLEncoding.EncodeToString(decoded) != encoded {
		return "", fmt.Errorf("%w: invalid %s", ErrInvalidScope, name)
	}
	value := string(decoded)
	for _, r := range value {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: invalid %s", ErrInvalidScope, name)
		}
	}
	return value, nil
}

func parsePort(value string) (int, error) {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return 0, fmt.Errorf("%w: invalid port", ErrInvalidScope)
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return 0, fmt.Errorf("%w: invalid port", ErrInvalidScope)
		}
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("%w: invalid port", ErrInvalidScope)
	}
	return port, nil
}

func validKeyID(value string) bool {
	if len(value) != 1 {
		return false
	}
	c := value[0]
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')
}
