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

package credentialvault

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustTestKeyring(t *testing.T, activeKid string, keys map[string][]byte) *Keyring {
	t.Helper()
	kr, err := NewKeyring(activeKid, keys)
	require.NoError(t, err)
	return kr
}

func TestSealAndOpenRoundTripAllScopes(t *testing.T) {
	kr := mustTestKeyring(t, "kek-2026-12", map[string][]byte{
		"kek-2026-12": testKeyBytes(0x41),
		"kek-2026-09": testKeyBytes(0x42),
	})
	body := sampleVaultFileBody()

	for _, scope := range []string{VaultScopeLocal, VaultScopeCheckpoint, VaultScopeTemplate} {
		t.Run(scope, func(t *testing.T) {
			sealed, err := SealVaultFile("rt-1", "att-1", 7, body, kr, scope, "uid-source")
			require.NoError(t, err)
			assert.True(t, bytes.HasSuffix(sealed, []byte("\n")))
			assert.NotContains(t, string(sealed), "sekret", "sealed envelope must not leak credential plaintext")
			assert.NotContains(t, string(sealed), `"v":1`)

			var env SealedVaultEnvelope
			require.NoError(t, json.Unmarshal(sealed, &env))
			assert.Equal(t, SealedVaultFormat, env.Format)
			assert.Equal(t, SealedVaultAlg, env.Alg)
			assert.Equal(t, "kek-2026-12", env.Kid)
			assert.Equal(t, scope, env.Scope)
			assert.NotContains(t, env.WrappedDEK, "=", "must use unpadded base64")
			assert.NotContains(t, env.DEKNonce, "=")
			assert.NotContains(t, env.Nonce, "=")
			assert.NotContains(t, env.Ciphertext, "=")

			// Template scope opens under any fresh clone UID; local/checkpoint
			// require the exact owning UID.
			openUID := "uid-source"
			if scope == VaultScopeTemplate {
				openUID = "uid-clone-different"
			}
			vf, gotBody, meta, err := OpenVaultFile(sealed, kr, scope, openUID)
			require.NoError(t, err)
			assert.True(t, meta.Sealed)
			assert.Equal(t, "kek-2026-12", meta.Kid)
			assert.Equal(t, scope, meta.Scope)
			assert.Equal(t, VaultFileVersion, vf.Version)
			assert.Equal(t, "rt-1", vf.Incarnation)
			assert.Equal(t, "att-1", vf.AttachmentID)
			assert.Equal(t, int64(7), vf.Revision)
			assert.Equal(t, body, gotBody)
		})
	}
}

func TestOpenVaultFileScopeAndAADIsolation(t *testing.T) {
	kr := mustTestKeyring(t, "k1", map[string][]byte{"k1": testKeyBytes(0x55)})
	otherPoolKR := mustTestKeyring(t, "k1", map[string][]byte{"k1": testKeyBytes(0x66)})

	checkpointBlob, err := SealVaultFile("rt-1", "att-1", 1, sampleVaultFileBody(), kr, VaultScopeCheckpoint, "uid-1")
	require.NoError(t, err)
	templateBlob, err := SealVaultFile("rt-1", "att-1", 1, sampleVaultFileBody(), kr, VaultScopeTemplate, "uid-1")
	require.NoError(t, err)
	localBlob, err := SealVaultFile("rt-1", "att-1", 1, sampleVaultFileBody(), kr, VaultScopeLocal, "uid-1")
	require.NoError(t, err)

	// Cross-sandbox checkpoint replay fails AEAD authentication.
	_, _, _, err = OpenVaultFile(checkpointBlob, kr, VaultScopeCheckpoint, "uid-2")
	assert.ErrorIs(t, err, ErrVaultDecryptFailed)

	// Cross-kind downgrade: checkpoint imported as template or local fails scope check.
	_, _, _, err = OpenVaultFile(checkpointBlob, kr, VaultScopeTemplate, "uid-1")
	assert.ErrorIs(t, err, ErrVaultScopeMismatch)
	_, _, _, err = OpenVaultFile(checkpointBlob, kr, VaultScopeLocal, "uid-1")
	assert.ErrorIs(t, err, ErrVaultScopeMismatch)

	// Template imported as checkpoint fails scope check.
	_, _, _, err = OpenVaultFile(templateBlob, kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrVaultScopeMismatch)

	// Template imported on a different pool keyring fails AEAD authentication.
	_, _, _, err = OpenVaultFile(templateBlob, otherPoolKR, VaultScopeTemplate, "uid-clone")
	assert.ErrorIs(t, err, ErrVaultDecryptFailed)

	// Local file cannot be imported as checkpoint, template, or unscoped legacy import.
	_, _, _, err = OpenVaultFile(localBlob, kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrVaultScopeMismatch)
	_, _, _, err = OpenVaultFile(localBlob, kr, VaultScopeTemplate, "uid-1")
	assert.ErrorIs(t, err, ErrVaultScopeMismatch)
	_, _, _, err = OpenVaultFile(localBlob, kr, "", "uid-1")
	assert.ErrorIs(t, err, ErrVaultScopeMismatch)

	// Legacy Fastlet compatibility (expectedScope == ""): accepts checkpoint
	// (binding uid-1) and template, still rejects cross-sandbox checkpoint.
	_, _, meta, err := OpenVaultFile(checkpointBlob, kr, "", "uid-1")
	require.NoError(t, err)
	assert.Equal(t, VaultScopeCheckpoint, meta.Scope)

	_, _, _, err = OpenVaultFile(checkpointBlob, kr, "", "uid-2")
	assert.ErrorIs(t, err, ErrVaultDecryptFailed)

	_, _, meta, err = OpenVaultFile(templateBlob, kr, "", "uid-clone")
	require.NoError(t, err)
	assert.Equal(t, VaultScopeTemplate, meta.Scope)
}

func TestOpenVaultFileTamperEveryFieldRejected(t *testing.T) {
	kr := mustTestKeyring(t, "k1", map[string][]byte{
		"k1": testKeyBytes(0x71),
		"k2": testKeyBytes(0x72),
	})
	sealed, err := SealVaultFile("rt-1", "att-1", 2, sampleVaultFileBody(), kr, VaultScopeCheckpoint, "uid-1")
	require.NoError(t, err)

	var base SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(sealed, &base))

	flipFirstByte := func(b64 string) string {
		raw, err := base64.RawStdEncoding.DecodeString(b64)
		require.NoError(t, err)
		raw[0] ^= 0x01
		return base64.RawStdEncoding.EncodeToString(raw)
	}

	cases := []struct {
		name    string
		mutate  func(*SealedVaultEnvelope)
		wantErr error
	}{
		{
			name:    "format",
			mutate:  func(e *SealedVaultEnvelope) { e.Format = "opensandbox.vault.sealed.v2" },
			wantErr: ErrUnsupportedVaultFormat,
		},
		{
			name:   "alg",
			mutate: func(e *SealedVaultEnvelope) { e.Alg = "AES-128-GCM" },
		},
		{
			name:    "kid swapped to other known key",
			mutate:  func(e *SealedVaultEnvelope) { e.Kid = "k2" },
			wantErr: ErrVaultDecryptFailed,
		},
		{
			name:    "kid swapped to unknown key",
			mutate:  func(e *SealedVaultEnvelope) { e.Kid = "k-missing" },
			wantErr: ErrUnknownVaultKeyID,
		},
		{
			name:    "scope",
			mutate:  func(e *SealedVaultEnvelope) { e.Scope = VaultScopeTemplate },
			wantErr: ErrVaultScopeMismatch,
		},
		{
			name:    "wrappedDek",
			mutate:  func(e *SealedVaultEnvelope) { e.WrappedDEK = flipFirstByte(e.WrappedDEK) },
			wantErr: ErrVaultDecryptFailed,
		},
		{
			name:    "dekNonce",
			mutate:  func(e *SealedVaultEnvelope) { e.DEKNonce = flipFirstByte(e.DEKNonce) },
			wantErr: ErrVaultDecryptFailed,
		},
		{
			name:    "nonce",
			mutate:  func(e *SealedVaultEnvelope) { e.Nonce = flipFirstByte(e.Nonce) },
			wantErr: ErrVaultDecryptFailed,
		},
		{
			name:    "ciphertext",
			mutate:  func(e *SealedVaultEnvelope) { e.Ciphertext = flipFirstByte(e.Ciphertext) },
			wantErr: ErrVaultDecryptFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mut := base
			tc.mutate(&mut)
			raw, err := json.Marshal(mut)
			require.NoError(t, err)
			_, _, _, err = OpenVaultFile(raw, kr, VaultScopeCheckpoint, "uid-1")
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

func TestOpenVaultFileLegacyDualReadAndUnconfiguredFailClosed(t *testing.T) {
	kr := mustTestKeyring(t, "k1", map[string][]byte{"k1": testKeyBytes(0x88)})

	// Legacy Plaintext v1 passes through both with and without a keyring.
	plain, err := EncodeVaultFile("rt-1", "att-1", 4, sampleVaultFileBody())
	require.NoError(t, err)
	for _, ring := range []*Keyring{nil, kr} {
		vf, body, meta, err := OpenVaultFile(plain, ring, VaultScopeCheckpoint, "uid-1")
		require.NoError(t, err)
		assert.False(t, meta.Sealed)
		assert.Equal(t, int64(4), vf.Revision)
		assert.Len(t, body.Credentials, 1)
	}

	// Bare "v": 2 without "format" still surfaces ErrUnsupportedFileVersion.
	v2 := []byte(`{"v":2,"kid":"k1","alg":"A256GCM","ct":"cGxhaW50ZXh0"}` + "\n")
	_, _, _, err = OpenVaultFile(v2, kr, VaultScopeLocal, "uid-1")
	assert.ErrorIs(t, err, ErrUnsupportedFileVersion)

	// Sealed envelope carries top-level "v": 2 so legacy DecodeVaultFile
	// (older Egress rollback) surfaces ErrUnsupportedFileVersion instead of
	// treating it as corrupt v1 and quarantining it.
	sealed, err := SealVaultFile("rt-1", "att-1", 4, sampleVaultFileBody(), kr, VaultScopeCheckpoint, "uid-1")
	require.NoError(t, err)
	var sealedObj SealedVaultEnvelope
	require.NoError(t, json.Unmarshal(sealed, &sealedObj))
	assert.Equal(t, SealedVaultEnvelopeVersion, sealedObj.Version)
	_, _, decLegacyErr := DecodeVaultFile(sealed)
	assert.ErrorIs(t, decLegacyErr, ErrUnsupportedFileVersion)

	// InspectVaultFileKeyID reports the sealed kid or "plaintext" without decrypting.
	assert.Equal(t, "k1", InspectVaultFileKeyID(sealed))
	assert.Equal(t, VaultLocalKeyIDPlaintext, InspectVaultFileKeyID(plain))
	assert.Equal(t, "", InspectVaultFileKeyID(v2))

	// Sealed envelope without keyring fails closed with ErrVaultKeyringUnconfigured.
	_, _, _, err = OpenVaultFile(sealed, nil, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrVaultKeyringUnconfigured)

	// Future sealed format with extra fields surfaces ErrUnsupportedVaultFormat.
	futureSealed := []byte(`{"v":2,"format":"opensandbox.vault.sealed.v2","alg":"XCHACHA20","extra":true}` + "\n")
	_, _, _, err = OpenVaultFile(futureSealed, kr, VaultScopeLocal, "uid-1")
	assert.ErrorIs(t, err, ErrUnsupportedVaultFormat)

	// Future sealed version v=3 surfaces ErrUnsupportedFileVersion.
	futureVer := strings.Replace(string(sealed), `"v":2,`, `"v":3,`, 1)
	_, _, _, err = OpenVaultFile([]byte(futureVer), kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrUnsupportedFileVersion)

	// Ambiguous envelope mixing format with plaintext v=1 is rejected.
	mixedV1 := strings.Replace(string(sealed), `"v":2,`, `"v":1,`, 1)
	_, _, _, err = OpenVaultFile([]byte(mixedV1), kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrMalformedSealedVault)

	// Duplicate top-level key in sealed envelope is rejected.
	dupKey := strings.Replace(string(sealed), `"v":2,`, `"v":2,"v":2,`, 1)
	_, _, _, err = OpenVaultFile([]byte(dupKey), kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrMalformedSealedVault)

	// Trailing JSON after sealed envelope is rejected.
	_, _, _, err = OpenVaultFile(append(bytes.Clone(sealed), []byte(`{}`)...), kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrMalformedSealedVault)

	// Malformed Base64 or truncated nonce/wrappedDek fields in a recognized sealed
	// envelope must classify as ErrMalformedSealedVault so callers fail closed.
	badBase64Obj := sealedObj
	badBase64Obj.Ciphertext = "!!!not-valid-base64!!!"
	badBase64Raw, err := json.Marshal(badBase64Obj)
	require.NoError(t, err)
	_, _, _, err = OpenVaultFile(badBase64Raw, kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrMalformedSealedVault)

	shortNonceObj := sealedObj
	shortNonceObj.Nonce = base64.RawStdEncoding.EncodeToString([]byte("short"))
	shortNonceRaw, err := json.Marshal(shortNonceObj)
	require.NoError(t, err)
	_, _, _, err = OpenVaultFile(shortNonceRaw, kr, VaultScopeCheckpoint, "uid-1")
	assert.ErrorIs(t, err, ErrMalformedSealedVault)
}

func TestSealSizeCapsAndBounds(t *testing.T) {
	// MaxSealedVaultBundleBytes must cover a max-size VaultFile v1 and remain
	// strictly <= 4 MiB (matching fast-sandbox maxVaultBundleBytes).
	assert.Greater(t, MaxSealedVaultBundleBytes, MaxEncodedVaultFileBytes)
	assert.LessOrEqual(t, MaxSealedVaultBundleBytes, 4<<20)

	kr := mustTestKeyring(t, strings.Repeat("k", 64), map[string][]byte{
		strings.Repeat("k", 64): testKeyBytes(0x99),
	})

	// Exact MaxEncodedVaultFileBytes plaintext seals within MaxSealedVaultBundleBytes.
	maxPlain := bytes.Repeat([]byte("a"), MaxEncodedVaultFileBytes)
	sealed, err := SealVaultBytes(maxPlain, kr, VaultScopeCheckpoint, "uid-max-size")
	require.NoError(t, err)
	assert.LessOrEqual(t, len(sealed), MaxSealedVaultBundleBytes)

	// Exceeding MaxEncodedVaultFileBytes is rejected at seal time.
	_, err = SealVaultBytes(bytes.Repeat([]byte("a"), MaxEncodedVaultFileBytes+1), kr, VaultScopeCheckpoint, "uid-max-size")
	assert.ErrorIs(t, err, ErrVaultPayloadTooLarge)
}

func TestBuildVaultAADLengthPrefixedNoBoundaryShift(t *testing.T) {
	a := buildVaultAAD(SealedVaultEnvelopeVersion, "f", "alg", "k1", "checkpoint", "uid-1")
	b := buildVaultAAD(SealedVaultEnvelopeVersion, "f", "alg", "k1c", "heckpoint", "uid-1")
	c := buildVaultAAD(SealedVaultEnvelopeVersion+1, "f", "alg", "k1", "checkpoint", "uid-1")
	assert.NotEqual(t, a, b, "length-prefixed AAD must prevent field-boundary collisions")
	assert.NotEqual(t, a, c, "AAD must bind top-level envelope version v")
	assert.True(t, bytes.HasPrefix(a, []byte("osb-vault-aad-v1\x00")))
}
