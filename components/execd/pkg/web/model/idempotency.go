// Copyright 2025 The OpenSandbox Authors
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

package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	// IdempotencyKeyHeader carries a caller-chosen key that makes background
	// command creation at-most-once per key.
	IdempotencyKeyHeader = "Idempotency-Key"
	// IdempotencyKeyReplayedHeader is "true" on a response that replays the
	// command an earlier request with the same key started.
	IdempotencyKeyReplayedHeader = "Idempotency-Key-Replayed"
	// MaxIdempotencyKeyLength bounds the stored key size.
	MaxIdempotencyKeyLength = 255
)

// IdempotencyKeyFromHeader returns the Idempotency-Key value, or "" when the
// header is absent. A present key must be one value of 1 to 255 printable
// ASCII characters.
func IdempotencyKeyFromHeader(header http.Header) (string, error) {
	values := header.Values(IdempotencyKeyHeader)
	switch len(values) {
	case 0:
		return "", nil
	case 1:
	default:
		return "", fmt.Errorf("%s must be sent once", IdempotencyKeyHeader)
	}
	key := values[0]
	if key == "" || len(key) > MaxIdempotencyKeyLength {
		return "", fmt.Errorf("%s must be 1 to %d characters", IdempotencyKeyHeader, MaxIdempotencyKeyLength)
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return "", errors.New(IdempotencyKeyHeader + " must contain only printable ASCII characters")
		}
	}
	return key, nil
}

// IdempotencyFingerprint identifies the request for Idempotency-Key matching.
// encoding/json writes struct fields in declaration order and map keys in
// sorted order, and omitempty drops both nil and empty envs, so equal requests
// produce equal fingerprints.
func (r RunCommandRequest) IdempotencyFingerprint() string {
	// Marshal cannot fail: every field is a string, bool, integer, pointer to
	// integer, string slice or string map.
	data, _ := json.Marshal(r)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
