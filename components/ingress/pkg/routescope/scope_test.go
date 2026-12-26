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

package routescope

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVerifyCrossLanguageVector(t *testing.T) {
	verifier := &Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	scope, err := verifier.Verify("f1.dGVuYW50LWE.c2FuZGJveC0xMjM.44772.k.gtJzW337dCO-kStxh2GPfA")
	require.NoError(t, err)
	require.Equal(t, Scope{Namespace: "tenant-a", SandboxID: "sandbox-123", Port: 44772}, scope)
}

func TestVerifyRejectsOldSigningTag(t *testing.T) {
	verifier := &Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	_, err := verifier.Verify("f1.dGVuYW50LWE.c2FuZGJveC0xMjM.44772.k.uo11HjECmnSuCCRF3v-1AQ")
	require.ErrorIs(t, err, ErrUnauthorized)
}

func TestVerifyRejectsTamperedNamespace(t *testing.T) {
	verifier := &Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	_, err := verifier.Verify("f1.dGVuYW50LWI.c2FuZGJveC0xMjM.44772.k.gtJzW337dCO-kStxh2GPfA")
	require.ErrorIs(t, err, ErrUnauthorized)
}

func TestVerifyRejectsNonCanonicalBase64URL(t *testing.T) {
	verifier := &Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	for _, token := range []string{
		"f1.dGVuYW50LWE.c2FuZGJveC0xMjM.44772.k.gtJzW337dCO-kStxh2GPfB",
		"f1.dGVuYW50LWF.c2FuZGJveC0xMjM.44772.k.gtJzW337dCO-kStxh2GPfA",
	} {
		_, err := verifier.Verify(token)
		require.ErrorIs(t, err, ErrInvalidScope)
	}
}

func TestVerifyRejectsNonCanonicalPort(t *testing.T) {
	verifier := &Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	_, err := verifier.Verify("f1.dGVuYW50LWE.c2FuZGJveC0xMjM.+44772.k.gtJzW337dCO-kStxh2GPfA")
	require.ErrorIs(t, err, ErrInvalidScope)
}

func TestVerifyRejectsMalformedScope(t *testing.T) {
	verifier := &Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	_, err := verifier.Verify("f1.bad")
	require.True(t, errors.Is(err, ErrInvalidScope))
}

func mintV2Scope(secret []byte, keyID, namespace, sandboxID string, port int, expiresSec uint64) string {
	expiresB36 := strconv.FormatUint(expiresSec, 36)
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(fmt.Sprintf("opensandbox-fsb-route-v2\n%s\n%s\n%d\n%s\n", namespace, sandboxID, port, expiresB36)))
	mac := base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
	ns := base64.RawURLEncoding.EncodeToString([]byte(namespace))
	sb := base64.RawURLEncoding.EncodeToString([]byte(sandboxID))
	return fmt.Sprintf("f2.%s.%s.%d.%s.%s.%s", ns, sb, port, expiresB36, keyID, mac)
}

func TestVerifyV2CrossLanguageVector(t *testing.T) {
	verifier := &Verifier{
		Keys: map[string][]byte{"k": []byte("shared-secret")},
		Now:  func() time.Time { return time.Unix(1_900_000_000, 0) },
	}
	scope, err := verifier.Verify("f2.dGVuYW50LWE.ZnNiLTEyMw.8080.x2qxvk.k.vDooo0Snt9WTqZ9IP2jzmQ")
	require.NoError(t, err)
	require.Equal(t, Scope{
		Namespace:    "tenant-a",
		SandboxID:    "fsb-123",
		Port:         8080,
		ExpiresB36:   "x2qxvk",
		SignedAccess: true,
	}, scope)
}

func TestVerifyV2ScopeValidAndExpired(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	verifier := &Verifier{
		Keys: map[string][]byte{"k": []byte("shared-secret")},
		Now:  func() time.Time { return now },
	}
	token := mintV2Scope([]byte("shared-secret"), "k", "tenant-a", "fsb-123", 8080, uint64(now.Unix()+60))
	scope, err := verifier.Verify(token)
	require.NoError(t, err)
	require.Equal(t, Scope{
		Namespace:    "tenant-a",
		SandboxID:    "fsb-123",
		Port:         8080,
		ExpiresB36:   strconv.FormatUint(uint64(now.Unix()+60), 36),
		SignedAccess: true,
	}, scope)
	require.True(t, IsToken(token))

	expiredToken := mintV2Scope([]byte("shared-secret"), "k", "tenant-a", "fsb-123", 8080, uint64(now.Unix()-1))
	_, err = verifier.Verify(expiredToken)
	require.ErrorIs(t, err, ErrAccessExpired)
}

func TestVerifyV2RejectsTamperedOrInvalidExpires(t *testing.T) {
	verifier := &Verifier{
		Keys: map[string][]byte{"k": []byte("shared-secret")},
		Now:  func() time.Time { return time.Unix(1_900_000_000, 0) },
	}
	valid := mintV2Scope([]byte("shared-secret"), "k", "tenant-a", "fsb-123", 8080, 2_000_000_000)
	// Tamper expires segment without re-signing.
	tampered := valid[:len(valid)-28] + "z" + valid[len(valid)-27:]
	_, err := verifier.Verify(tampered)
	require.Error(t, err)

	// Invalid expires formats (leading zero, uppercase).
	ns := base64.RawURLEncoding.EncodeToString([]byte("tenant-a"))
	sb := base64.RawURLEncoding.EncodeToString([]byte("fsb-123"))
	for _, badExp := range []string{"", "01", "ABC", "zzzzzzzzzzzzzz"} {
		_, err := verifier.Verify(fmt.Sprintf("f2.%s.%s.8080.%s.k.gtJzW337dCO-kStxh2GPfA", ns, sb, badExp))
		require.ErrorIs(t, err, ErrInvalidScope)
	}
}
