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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

// ResolverCredentialSigner holds the ES512 (P-521) signing identity loaded from
// a read-only 0400 file mount. Private keys are never read from env vars.
type ResolverCredentialSigner struct {
	key *ecdsa.PrivateKey
	kid string
}

// Kid returns the signer's platform identifier (JWKS lookup key).
func (s *ResolverCredentialSigner) Kid() string { return s.kid }

// PublicJWK returns the RFC 7517 public JWK for this signer.
func (s *ResolverCredentialSigner) PublicJWK() (map[string]string, error) {
	return ECPublicKeyToJWK(&s.key.PublicKey, s.kid)
}

// fingerprint identifies the loaded (kid, private key) pair so the lazy
// process-wide provider detects key rotation and swaps its memoized manager.
func (s *ResolverCredentialSigner) fingerprint() string {
	var dBuf [es512CoordBytes]byte
	s.key.D.FillBytes(dBuf[:])
	h := sha256.New()
	_, _ = h.Write([]byte(s.kid))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(dBuf[:])
	return hex.EncodeToString(h.Sum(nil))
}

// Mint signs one ES512 JWT for (subject, audience) with a 15m TTL and fresh jti.
func (s *ResolverCredentialSigner) Mint(subject, audience string, now time.Time) (string, error) {
	jti, err := newCredentialJTI()
	if err != nil {
		return "", err
	}
	return mintResolverCredential(s.key, s.kid, subject, audience, now.Unix(), now.Add(CredentialTTLMax).Unix(), jti)
}

// LoadResolverCredentialSigner loads the ES512 signer from the read-only key
// directory specified by OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR. Returns
// (nil, nil) when the directory env is unset so unix:// and inline vaults keep
// serving without caller-auth provisioning.
func LoadResolverCredentialSigner() (*ResolverCredentialSigner, error) {
	return loadResolverCredentialSigner(os.Getenv, os.ReadFile)
}

func loadResolverCredentialSigner(getenv func(string) string, readFile func(string) ([]byte, error)) (*ResolverCredentialSigner, error) {
	dir := strings.TrimSpace(getenv(constants.EnvCredentialResolverSigningKeyDir))
	if dir == "" {
		return nil, nil
	}
	keyPath := filepath.Join(dir, constants.CredentialResolverSigningKeyFile)
	data, err := readFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("resolver caller-auth signing key: read %s: %w", keyPath, err)
	}
	kid := strings.TrimSpace(getenv(constants.EnvCredentialResolverSigningKid))
	if kid == "" {
		kidPath := filepath.Join(dir, constants.CredentialResolverSigningKidFile)
		if kidData, kidErr := readFile(kidPath); kidErr == nil {
			kid = strings.TrimSpace(string(kidData))
		}
	}
	if kid == "" {
		return nil, fmt.Errorf("resolver caller-auth signing key: %s is required with %s", constants.EnvCredentialResolverSigningKid, constants.EnvCredentialResolverSigningKeyDir)
	}
	parsedKid, ok := ParseCredentialKid(kid)
	if !ok {
		return nil, fmt.Errorf("resolver caller-auth signing key: kid %q does not match the platform identifier grammar", kid)
	}
	if parsedKid.Kind == CredentialKidSidecar {
		if sandboxID := strings.TrimSpace(getenv(constants.EnvSandboxID)); sandboxID != "" && parsedKid.SandboxID != sandboxID {
			return nil, fmt.Errorf("resolver caller-auth signing key: sidecar kid sandboxId %q does not match %s %q", parsedKid.SandboxID, constants.EnvSandboxID, sandboxID)
		}
	}
	return signerFromPEM(data, kid, keyPath)
}

func signerFromPEM(pemBytes []byte, kid, source string) (*ResolverCredentialSigner, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("resolver caller-auth signing key (%s): not a PEM block", source)
	}
	var key *ecdsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		ecKey, ok := parsed.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("resolver caller-auth signing key (%s): key type is %T, want ECDSA P-521", source, parsed)
		}
		key = ecKey
	} else if ecKey, ecErr := x509.ParseECPrivateKey(block.Bytes); ecErr == nil {
		key = ecKey
	} else {
		return nil, fmt.Errorf("resolver caller-auth signing key (%s): parse private key: %w", source, err)
	}
	if key.Curve != elliptic.P521() {
		return nil, fmt.Errorf("resolver caller-auth signing key (%s): curve is %s, want P-521", source, key.Curve.Params().Name)
	}
	return &ResolverCredentialSigner{key: key, kid: kid}, nil
}
