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
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// SealedVaultEnvelopeVersion is the top-level "v" field carried by
	// OSEP-0040 sealed vault envelopes so older Egress builds whose
	// DecodeVaultFile checks "v" > 1 return ErrUnsupportedFileVersion and
	// preserve local files across rollbacks instead of quarantining them.
	SealedVaultEnvelopeVersion = 2
	// SealedVaultFormat identifies the OSEP-0040 outer AEAD envelope format.
	SealedVaultFormat = "opensandbox.vault.sealed.v1"
	// SealedVaultAlg is the AEAD algorithm used for DEK wrapping and payload sealing.
	SealedVaultAlg = "AES-256-GCM"

	// VaultLocalKeyIDPlaintext is the sentinel reported in status
	// vaultLocalKeyIds for unsealed Plaintext v1 local vault files.
	VaultLocalKeyIDPlaintext = "plaintext"

	// Canonical vault persistence and transfer scopes bound into AEAD AAD.
	VaultScopeLocal      = "local"
	VaultScopeCheckpoint = "checkpoint"
	VaultScopeTemplate   = "template"

	vaultAADPrefix     = "osb-vault-aad-v1\x00"
	vaultGCMNonceBytes = 12
	vaultGCMTagBytes   = 16

	// MaxSealedVaultBundleBytes bounds a sealed vault bundle carrying a
	// max-size VaultFile v1 payload (base64 expansion of AES-256-GCM
	// ciphertext+tag plus outer JSON framing), strictly <= 4 MiB to match
	// fast-sandbox's maxVaultBundleBytes.
	MaxSealedVaultBundleBytes = ((MaxEncodedVaultFileBytes+vaultGCMTagBytes+2)/3)*4 + 4<<10
)

var (
	// ErrVaultKeyringUnconfigured indicates a sealed envelope was presented
	// when no vault keyring is configured on egress.
	ErrVaultKeyringUnconfigured = errors.New("vault keyring is not configured")
	// ErrUnknownVaultKeyID indicates the envelope's kid is not present in the
	// loaded keyring.
	ErrUnknownVaultKeyID = errors.New("unknown vault key id")
	// ErrVaultScopeMismatch indicates the envelope's scope does not match the
	// caller's expected persistence/transfer scope.
	ErrVaultScopeMismatch = errors.New("vault scope mismatch")
	// ErrVaultDecryptFailed indicates AEAD key-unwrap or payload decryption
	// failed (tampered envelope, wrong key, or AAD mismatch).
	ErrVaultDecryptFailed = errors.New("vault envelope authentication failed")
	// ErrVaultPayloadTooLarge indicates plaintext VaultFile bytes exceed
	// MaxEncodedVaultFileBytes.
	ErrVaultPayloadTooLarge = errors.New("vault plaintext exceeds maximum encoded vault file size")
	// ErrUnsupportedVaultFormat indicates an unrecognized outer sealed envelope
	// format version (preserved rather than quarantined on local reloads).
	ErrUnsupportedVaultFormat = errors.New("unsupported sealed vault format")
	// ErrMalformedSealedVault indicates a recognized sealed vault envelope has
	// malformed framing, fields, Base64 encoding, or nonce/ciphertext lengths.
	ErrMalformedSealedVault = errors.New("malformed sealed vault envelope")
)

// SealedVaultEnvelope is the outer JSON envelope written on disk and across
// snapshot transfers when vault at-rest encryption is enabled (OSEP-0040).
type SealedVaultEnvelope struct {
	Version    int    `json:"v"`
	Format     string `json:"format"`
	Alg        string `json:"alg"`
	Kid        string `json:"kid"`
	Scope      string `json:"scope"`
	WrappedDEK string `json:"wrappedDek"`
	DEKNonce   string `json:"dekNonce"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// OpenVaultMeta reports non-sensitive metadata about how a vault file/bundle
// was decoded.
type OpenVaultMeta struct {
	Sealed bool
	Kid    string
	Scope  string
}

// IsSealedWith reports whether data is an opensandbox.vault.sealed.v1 envelope
// claiming the given kid and scope without decrypting it (used to avoid
// redundant local re-seals during live key rotation).
func IsSealedWith(data []byte, kid, scope string) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return false
	}
	var env SealedVaultEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return false
	}
	return env.Version == SealedVaultEnvelopeVersion &&
		env.Format == SealedVaultFormat &&
		env.Alg == SealedVaultAlg &&
		env.Kid == kid &&
		env.Scope == scope
}

// InspectVaultFileKeyID returns the non-sensitive key ID claimed by a local
// vault file without decrypting it: the sealed envelope's kid for OSEP-0040
// files, VaultLocalKeyIDPlaintext ("plaintext") for legacy Plaintext v1 files,
// or "" if the payload cannot be classified.
func InspectVaultFileKeyID(data []byte) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ""
	}
	top := inspectVaultTopLevelKeys(trimmed)
	if top.duplicateKey != "" || top.hasTrailing {
		return ""
	}
	if !top.hasFormat {
		if top.hasVersion && top.versionVal == VaultFileVersion {
			return VaultLocalKeyIDPlaintext
		}
		return ""
	}
	if top.formatVal != SealedVaultFormat || !top.hasVersion || top.versionVal != SealedVaultEnvelopeVersion {
		return ""
	}
	var env SealedVaultEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return ""
	}
	return strings.TrimSpace(env.Kid)
}

// SealVaultFile encodes a VaultFile v1 payload and seals it in memory using
// AES-256-GCM envelope encryption under the keyring's active key.
func SealVaultFile(incarnation, attachmentID string, revision int64, body VaultFileBody, keyring *Keyring, scope, sandboxUID string) ([]byte, error) {
	plain, err := EncodeVaultFile(incarnation, attachmentID, revision, body)
	if err != nil {
		return nil, err
	}
	return SealVaultBytes(plain, keyring, scope, sandboxUID)
}

// SealVaultBytes seals canonical VaultFile v1 bytes in memory using AES-256-GCM
// envelope encryption under keyring's activeKid and the scope-bound canonical AAD.
func SealVaultBytes(plaintext []byte, keyring *Keyring, scope, sandboxUID string) ([]byte, error) {
	if keyring == nil {
		return nil, ErrVaultKeyringUnconfigured
	}
	if len(plaintext) == 0 {
		return nil, fmt.Errorf("vault plaintext cannot be empty")
	}
	if len(plaintext) > MaxEncodedVaultFileBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrVaultPayloadTooLarge, len(plaintext), MaxEncodedVaultFileBytes)
	}
	aadUID, err := scopeAADSandboxUID(scope, sandboxUID)
	if err != nil {
		return nil, err
	}
	kid, kek := keyring.ActiveKey()
	aad := buildVaultAAD(SealedVaultEnvelopeVersion, SealedVaultFormat, SealedVaultAlg, kid, scope, aadUID)

	dek := make([]byte, VaultKeyBytes)
	defer clear(dek)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return nil, fmt.Errorf("generate vault DEK: %w", err)
	}
	var dekNonce [vaultGCMNonceBytes]byte
	if _, err := io.ReadFull(rand.Reader, dekNonce[:]); err != nil {
		return nil, fmt.Errorf("generate vault DEK nonce: %w", err)
	}
	var payloadNonce [vaultGCMNonceBytes]byte
	if _, err := io.ReadFull(rand.Reader, payloadNonce[:]); err != nil {
		return nil, fmt.Errorf("generate vault payload nonce: %w", err)
	}

	wrappedDEK, err := aesGCMSeal(kek[:], dekNonce[:], dek, aad)
	if err != nil {
		return nil, fmt.Errorf("wrap vault DEK: %w", err)
	}
	ciphertext, err := aesGCMSeal(dek, payloadNonce[:], plaintext, aad)
	if err != nil {
		return nil, fmt.Errorf("seal vault payload: %w", err)
	}

	env := SealedVaultEnvelope{
		Version:    SealedVaultEnvelopeVersion,
		Format:     SealedVaultFormat,
		Alg:        SealedVaultAlg,
		Kid:        kid,
		Scope:      scope,
		WrappedDEK: base64.RawStdEncoding.EncodeToString(wrappedDEK),
		DEKNonce:   base64.RawStdEncoding.EncodeToString(dekNonce[:]),
		Nonce:      base64.RawStdEncoding.EncodeToString(payloadNonce[:]),
		Ciphertext: base64.RawStdEncoding.EncodeToString(ciphertext),
	}
	out, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("encode sealed vault envelope: %w", err)
	}
	return append(out, '\n'), nil
}

// OpenVaultFile decodes either a legacy unsealed Plaintext v1 VaultFile or an
// OSEP-0040 sealed envelope (`opensandbox.vault.sealed.v1`).
//
// When expectedScope is non-empty ("local", "checkpoint", or "template"), a
// sealed envelope's scope must match it exactly. When expectedScope is empty
// (legacy Fastlet import compatibility during rolling upgrade), only
// "checkpoint" and "template" are accepted ("local" is always rejected).
func OpenVaultFile(data []byte, keyring *Keyring, expectedScope, sandboxUID string) (VaultFile, VaultFileBody, OpenVaultMeta, error) {
	var (
		emptyVF   VaultFile
		emptyBody VaultFileBody
		emptyMeta OpenVaultMeta
	)
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("vault file is empty")
	}

	top := inspectVaultTopLevelKeys(trimmed)
	if !top.hasFormat {
		// Unsealed Plaintext v1 (or bare v2+ / malformed JSON): delegate
		// directly to DecodeVaultFile to preserve version-hint semantics.
		vf, body, err := DecodeVaultFile(trimmed)
		if err != nil {
			return emptyVF, emptyBody, emptyMeta, err
		}
		return vf, body, OpenVaultMeta{Sealed: false}, nil
	}
	if top.duplicateKey != "" {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: ambiguous vault envelope contains duplicate top-level field %q", ErrMalformedSealedVault, top.duplicateKey)
	}
	if top.hasTrailing {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: sealed vault envelope contains trailing data", ErrMalformedSealedVault)
	}
	if top.hasVersion && top.versionVal == VaultFileVersion {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: ambiguous vault envelope mixes format with plaintext v=%d", ErrMalformedSealedVault, VaultFileVersion)
	}

	// Check format identifier before strict schema decoding so future sealed
	// format versions with additional fields remain distinguishable via
	// ErrUnsupportedVaultFormat.
	if top.formatVal != "" && top.formatVal != SealedVaultFormat {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w %q (want %q)", ErrUnsupportedVaultFormat, top.formatVal, SealedVaultFormat)
	}
	if top.hasVersion && top.versionVal > SealedVaultEnvelopeVersion {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w %d (newer than supported sealed version %d)", ErrUnsupportedFileVersion, top.versionVal, SealedVaultEnvelopeVersion)
	}

	var env SealedVaultEnvelope
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: decode sealed vault envelope: %v", ErrMalformedSealedVault, err)
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); err != io.EOF {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: sealed vault envelope contains trailing data", ErrMalformedSealedVault)
	}
	if env.Version != SealedVaultEnvelopeVersion {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: invalid sealed vault version %d (want %d)", ErrMalformedSealedVault, env.Version, SealedVaultEnvelopeVersion)
	}
	if env.Format != SealedVaultFormat {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w %q (want %q)", ErrUnsupportedVaultFormat, env.Format, SealedVaultFormat)
	}
	if env.Alg != SealedVaultAlg {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: unsupported sealed vault algorithm %q (want %q)", ErrMalformedSealedVault, env.Alg, SealedVaultAlg)
	}
	if keyring == nil {
		return emptyVF, emptyBody, emptyMeta, ErrVaultKeyringUnconfigured
	}

	expectedScope = strings.TrimSpace(expectedScope)
	if expectedScope != "" {
		if !isValidVaultScope(expectedScope) {
			return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: invalid expected scope %q", ErrVaultScopeMismatch, expectedScope)
		}
		if env.Scope != expectedScope {
			return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: envelope scope %q does not match expected %q", ErrVaultScopeMismatch, env.Scope, expectedScope)
		}
	} else {
		if env.Scope != VaultScopeCheckpoint && env.Scope != VaultScopeTemplate {
			return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: envelope scope %q is not permitted for unscoped import", ErrVaultScopeMismatch, env.Scope)
		}
	}

	aadUID, err := scopeAADSandboxUID(env.Scope, sandboxUID)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, err
	}
	kek, ok := keyring.Key(env.Kid)
	if !ok {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w %q", ErrUnknownVaultKeyID, env.Kid)
	}

	dekNonce, err := decodeStrictBase64Field("dekNonce", env.DEKNonce)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, err
	}
	if len(dekNonce) != vaultGCMNonceBytes {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: invalid sealed vault dekNonce length %d (want %d)", ErrMalformedSealedVault, len(dekNonce), vaultGCMNonceBytes)
	}
	payloadNonce, err := decodeStrictBase64Field("nonce", env.Nonce)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, err
	}
	if len(payloadNonce) != vaultGCMNonceBytes {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: invalid sealed vault nonce length %d (want %d)", ErrMalformedSealedVault, len(payloadNonce), vaultGCMNonceBytes)
	}
	wrappedDEK, err := decodeStrictBase64Field("wrappedDek", env.WrappedDEK)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, err
	}
	if len(wrappedDEK) != VaultKeyBytes+vaultGCMTagBytes {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: invalid sealed vault wrappedDek length %d (want %d)", ErrMalformedSealedVault, len(wrappedDEK), VaultKeyBytes+vaultGCMTagBytes)
	}
	ciphertext, err := decodeStrictBase64Field("ciphertext", env.Ciphertext)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, err
	}
	if len(ciphertext) < vaultGCMTagBytes {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: invalid sealed vault ciphertext length %d", ErrMalformedSealedVault, len(ciphertext))
	}

	aad := buildVaultAAD(env.Version, env.Format, env.Alg, env.Kid, env.Scope, aadUID)
	dek, err := aesGCMOpen(kek[:], dekNonce, wrappedDEK, aad)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: unwrap DEK: %v", ErrVaultDecryptFailed, err)
	}
	defer clear(dek)
	if len(dek) != VaultKeyBytes {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: unwrapped DEK length %d", ErrVaultDecryptFailed, len(dek))
	}

	plaintext, err := aesGCMOpen(dek, payloadNonce, ciphertext, aad)
	if err != nil {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: open payload: %v", ErrVaultDecryptFailed, err)
	}
	if len(plaintext) > MaxEncodedVaultFileBytes {
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: %d > %d", ErrVaultPayloadTooLarge, len(plaintext), MaxEncodedVaultFileBytes)
	}

	vf, body, err := DecodeVaultFile(plaintext)
	if err != nil {
		if errors.Is(err, ErrUnsupportedFileVersion) {
			return emptyVF, emptyBody, emptyMeta, err
		}
		return emptyVF, emptyBody, emptyMeta, fmt.Errorf("%w: decode inner vault file: %v", ErrMalformedSealedVault, err)
	}
	return vf, body, OpenVaultMeta{
		Sealed: true,
		Kid:    env.Kid,
		Scope:  env.Scope,
	}, nil
}

func isValidVaultScope(scope string) bool {
	return scope == VaultScopeLocal || scope == VaultScopeCheckpoint || scope == VaultScopeTemplate
}

func scopeAADSandboxUID(scope, sandboxUID string) (string, error) {
	switch scope {
	case VaultScopeLocal, VaultScopeCheckpoint:
		uid := strings.TrimSpace(sandboxUID)
		if uid == "" {
			return "", fmt.Errorf("sandbox UID is required for vault scope %q", scope)
		}
		return uid, nil
	case VaultScopeTemplate:
		return "", nil
	default:
		return "", fmt.Errorf("%w: unknown scope %q", ErrVaultScopeMismatch, scope)
	}
}

// buildVaultAAD constructs the unambiguous, length-prefixed canonical AAD
// specified in OSEP-0040 Section 2.
func buildVaultAAD(version int, format, alg, kid, scope, sandboxUID string) []byte {
	total := len(vaultAADPrefix) +
		4 +
		5*4 +
		len(format) + len(alg) + len(kid) + len(scope) + len(sandboxUID)
	buf := make([]byte, 0, total)
	buf = append(buf, vaultAADPrefix...)
	var verBuf [4]byte
	binary.BigEndian.PutUint32(verBuf[:], uint32(version))
	buf = append(buf, verBuf[:]...)
	for _, field := range []string{format, alg, kid, scope, sandboxUID} {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(field)))
		buf = append(buf, lenBuf[:]...)
		buf = append(buf, field...)
	}
	return buf
}

func decodeStrictBase64Field(name, encoded string) ([]byte, error) {
	if encoded == "" {
		return nil, fmt.Errorf("%w: sealed vault field %q is empty", ErrMalformedSealedVault, name)
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: decode sealed vault field %q: %v", ErrMalformedSealedVault, name, err)
	}
	return raw, nil
}

func aesGCMSeal(key, nonce, plaintext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Seal(nil, nonce, plaintext, aad), nil
}

func aesGCMOpen(key, nonce, ciphertext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ciphertext, aad)
}

type vaultTopLevelSummary struct {
	hasFormat    bool
	formatVal    string
	hasVersion   bool
	versionVal   int
	duplicateKey string
	hasTrailing  bool
}

func inspectVaultTopLevelKeys(data []byte) vaultTopLevelSummary {
	var out vaultTopLevelSummary
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return out
	}
	seen := make(map[string]struct{}, 10)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return out
		}
		key, ok := keyTok.(string)
		if !ok {
			return out
		}
		if _, dup := seen[key]; dup && out.duplicateKey == "" {
			out.duplicateKey = key
		}
		seen[key] = struct{}{}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return out
		}
		switch key {
		case "format":
			out.hasFormat = true
			var parsed string
			if err := json.Unmarshal(raw, &parsed); err == nil {
				out.formatVal = parsed
			}
		case "v":
			out.hasVersion = true
			var parsed int
			if err := json.Unmarshal(raw, &parsed); err == nil {
				out.versionVal = parsed
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return out
	}
	if _, err := dec.Token(); err != io.EOF {
		out.hasTrailing = true
	}
	return out
}
