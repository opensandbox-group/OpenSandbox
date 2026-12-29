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

// The per-subject vault file format (OSEP-0022 "Vault Storage"): a versioned
// server↔egress persistence contract, one file per subject at
// <egress-volume>/vault/<sandboxUid>.json. Conformance vectors live in
// testdata/vaultfile and pin the exact encoding both sides must agree on.
package credentialvault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// VaultFileVersion is the persisted vault file schema version. Version 2 is
// reserved for retired experimental strict-writer files and rejected as
// ErrUnsupportedFileVersion. Selector-free bodies keep writing v1 while
// selector-bearing bodies write v3.
const VaultFileVersion = 1

// VaultFileVersion3 is the v1 envelope/body extended with request-header
// selectors on binding matches. Readers that predate selectors treat v3 as
// unsupported and preserve the file instead of quarantining it.
const VaultFileVersion3 = 3

// MaxEncodedVaultFileBytes bounds one encoded vault file: a relay body up to
// maxCredentialVaultBodyBytes plus the envelope (version, fence, revision,
// JSON framing). Consumers sizing storage or transfers for vault files use
// this instead of re-deriving the body limit — a cap at the body size alone
// would reject files the egress itself wrote.
const MaxEncodedVaultFileBytes = maxCredentialVaultBodyBytes + 4<<10

// ErrUnsupportedFileVersion marks a DecodeVaultFile failure caused solely by
// an unknown schema version — structurally fine for a newer reader.
var ErrUnsupportedFileVersion = errors.New("unsupported vault file version")

// VaultFile is the versioned envelope of one subject's persisted vault
// revision. Incarnation + AttachmentID record the owning runtime fence from
// the SET_BINDING envelope; a registration under a different fence — a reset,
// or a rebind that changed only the attachment — finds the file stale.
type VaultFile struct {
	Version      int             `json:"v"`
	Incarnation  string          `json:"incarnation"`
	AttachmentID string          `json:"attachmentId"`
	Revision     int64           `json:"revision"`
	Vault        json.RawMessage `json:"vault"`
}

// VaultFileBody is the OSEP-0012 vault JSON carried in VaultFile.Vault —
// exactly the credential vault create shape.
type VaultFileBody struct {
	Credentials []Credential `json:"credentials"`
	Bindings    []Binding    `json:"bindings"`
}

func vaultFileBodyHasRequestHeaders(body VaultFileBody) bool {
	for i := range body.Bindings {
		if len(body.Bindings[i].Match.RequestHeaders) > 0 {
			return true
		}
	}
	return false
}

// EncodeVaultFile renders the canonical bytes: version pinned to
// VaultFileVersion (or VaultFileVersion3 when the body carries request-header
// selectors), the owning runtime fence, the revision, the vault body.
// The output is deterministic (sorted content comes from the callers) and
// ends with a trailing newline, matching the policy file convention.
func EncodeVaultFile(incarnation, attachmentID string, revision int64, body VaultFileBody) ([]byte, error) {
	incarnation = strings.TrimSpace(incarnation)
	if incarnation == "" {
		return nil, fmt.Errorf("vault file incarnation cannot be blank")
	}
	attachmentID = strings.TrimSpace(attachmentID)
	if attachmentID == "" {
		return nil, fmt.Errorf("vault file attachmentId cannot be blank")
	}
	if revision < 1 {
		return nil, fmt.Errorf("vault file revision %d must be positive", revision)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode vault file body: %w", err)
	}
	version := VaultFileVersion
	if vaultFileBodyHasRequestHeaders(body) {
		version = VaultFileVersion3
	}
	out, err := json.Marshal(VaultFile{
		Version:      version,
		Incarnation:  incarnation,
		AttachmentID: attachmentID,
		Revision:     revision,
		Vault:        raw,
	})
	if err != nil {
		return nil, fmt.Errorf("encode vault file envelope: %w", err)
	}
	return append(out, '\n'), nil
}

// DecodeVaultFile parses the v1 envelope and the selector-bearing v3 shape.
// Unknown or unsupported schema versions (including reserved version 2) are
// reported as ErrUnsupportedFileVersion so callers preserve the original bytes
// rather than quarantine or overwrite them.
func DecodeVaultFile(data []byte) (VaultFile, VaultFileBody, error) {
	var body VaultFileBody
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return VaultFile{}, body, fmt.Errorf("vault file is empty")
	}
	hintedVersion, hasHintedVersion, duplicateVersion := vaultFileVersionHint(trimmed)
	var disc struct {
		Version *int `json:"v"`
	}
	if err := json.Unmarshal(trimmed, &disc); err != nil {
		if hasHintedVersion && hintedVersion > VaultFileVersion {
			return VaultFile{}, body, fmt.Errorf("%w %d (malformed v%d+ envelope): %v", ErrUnsupportedFileVersion, hintedVersion, VaultFileVersion+1, err)
		}
		return VaultFile{}, body, fmt.Errorf("decode vault file envelope: %w", err)
	}
	if duplicateVersion && hasHintedVersion && hintedVersion > VaultFileVersion {
		return VaultFile{}, body, fmt.Errorf("%w %d (duplicate version fields are ambiguous)", ErrUnsupportedFileVersion, hintedVersion)
	}
	if disc.Version != nil && (*disc.Version == 2 || *disc.Version > VaultFileVersion3) {
		return VaultFile{}, body, fmt.Errorf("%w %d (supported versions are %d and %d)", ErrUnsupportedFileVersion, *disc.Version, VaultFileVersion, VaultFileVersion3)
	}
	var vf VaultFile
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&vf); err != nil {
		return VaultFile{}, body, fmt.Errorf("decode vault file envelope: %w", err)
	}
	if vf.Version != VaultFileVersion && vf.Version != VaultFileVersion3 {
		return VaultFile{}, body, fmt.Errorf("invalid vault file version %d (want %d or %d)", vf.Version, VaultFileVersion, VaultFileVersion3)
	}
	if strings.TrimSpace(vf.Incarnation) == "" {
		return VaultFile{}, body, fmt.Errorf("vault file incarnation cannot be blank")
	}
	if strings.TrimSpace(vf.AttachmentID) == "" {
		return VaultFile{}, body, fmt.Errorf("vault file attachmentId cannot be blank")
	}
	if vf.Revision < 1 {
		return VaultFile{}, body, fmt.Errorf("vault file revision %d must be positive", vf.Revision)
	}
	if len(vf.Vault) == 0 {
		return VaultFile{}, body, fmt.Errorf("vault file body is missing")
	}
	bodyDec := json.NewDecoder(bytes.NewReader(vf.Vault))
	bodyDec.DisallowUnknownFields()
	if err := bodyDec.Decode(&body); err != nil {
		return VaultFile{}, body, fmt.Errorf("decode vault file body: %w", err)
	}
	if vf.Version == VaultFileVersion && vaultFileBodyHasRequestHeaders(body) {
		return VaultFile{}, body, fmt.Errorf("vault file body uses requestHeaders in version %d; selectors require version %d", vf.Version, VaultFileVersion3)
	}
	return vf, body, nil
}

// vaultFileVersionHint scans top-level version fields even when a later field
// is truncated. It records the highest numeric version and whether the field
// was repeated, so an ambiguous envelope containing v2 cannot be decoded as
// v1 just because the last duplicate happens to say v1.
func vaultFileVersionHint(data []byte) (int, bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return 0, false, false
	}
	version, found, duplicate := 0, false, false
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return version, found, duplicate
		}
		key, ok := keyToken.(string)
		if !ok {
			return version, found, duplicate
		}
		if key == "v" {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return version, found, duplicate
			}
			var parsed *int
			if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
				continue
			}
			if found {
				duplicate = true
			}
			if *parsed > version {
				version = *parsed
			}
			found = true
			continue
		}
		var ignored json.RawMessage
		if err := dec.Decode(&ignored); err != nil {
			return version, found, duplicate
		}
	}
	return version, found, duplicate
}
