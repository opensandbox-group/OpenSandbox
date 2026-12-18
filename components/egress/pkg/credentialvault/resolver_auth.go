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
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

// Resolver caller authentication (OSEP-0025): ES512 (ECDSA P-521 + SHA-512)
// compact JWTs attached to TCP resolve dials (https:// and loopback http://).

const (
	// EgressCredentialHeader is the single header carrying the compact JWT.
	EgressCredentialHeader = "OpenSandbox-Egress-Credential"
	// CredentialIssuer is the platform identifier matched by the resolver SDK.
	CredentialIssuer = "opensandbox"
	// CredentialAlgES512 is the pinned JOSE algorithm identifier.
	CredentialAlgES512 = "ES512"
	// CredentialTTLMax bounds exp - iat (15 minutes).
	CredentialTTLMax = 15 * time.Minute
	// CredentialRefreshAge triggers background refresh (12 minutes, 3m overlap).
	CredentialRefreshAge = 12 * time.Minute
	// CredentialLeeway mirrors the resolver-side verification leeway.
	CredentialLeeway = 30 * time.Second
	// credentialJTIBytes is the 128-bit random nonce minted per JWT.
	credentialJTIBytes = 16

	// RFC 7518 Section 3.4: P-521 coordinate byte length is ceil(521/8) = 66,
	// producing a fixed 132-byte IEEE P1363 signature (66B R || 66B S).
	es512CoordBytes = 66
	es512SigBytes   = es512CoordBytes * 2

	maxPoolKidNameLen = 253
)

const (
	// SidecarKidPattern matches sbx.<scope>.<sandboxId>.<incarnation>.
	SidecarKidPattern = `^sbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})$`
	// PoolKidPattern matches pool.<pool>.v<N> with RFC 1123 dotted pool names.
	PoolKidPattern = `^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$`
)

var (
	sidecarKidRegex = regexp.MustCompile(SidecarKidPattern)
	poolKidRegex    = regexp.MustCompile(PoolKidPattern)
)

// CredentialKidKind identifies whether a kid belongs to Sidecar or Fast Sandbox.
type CredentialKidKind string

const (
	CredentialKidSidecar CredentialKidKind = "sidecar"
	CredentialKidPool    CredentialKidKind = "pool"
)

// ParsedCredentialKid holds the validated components of a caller-auth kid.
type ParsedCredentialKid struct {
	Kind        CredentialKidKind
	Raw         string
	Scope       string // sidecar only: K8s namespace or "docker"
	SandboxID   string // sidecar only
	Incarnation string // sidecar only
	Pool        string // fast-sandbox only (<= 253 chars)
	Version     string // fast-sandbox only (e.g. "v1")
}

// ParseCredentialKid validates and parses kid against the OSEP-0025 grammar.
func ParseCredentialKid(kid string) (ParsedCredentialKid, bool) {
	if m := sidecarKidRegex.FindStringSubmatch(kid); m != nil {
		return ParsedCredentialKid{
			Kind:        CredentialKidSidecar,
			Raw:         kid,
			Scope:       m[1],
			SandboxID:   m[2],
			Incarnation: m[3],
		}, true
	}
	if m := poolKidRegex.FindStringSubmatch(kid); m != nil {
		if len(m[1]) > maxPoolKidNameLen {
			return ParsedCredentialKid{}, false
		}
		return ParsedCredentialKid{
			Kind:    CredentialKidPool,
			Raw:     kid,
			Pool:    m[1],
			Version: "v" + m[2],
		}, true
	}
	return ParsedCredentialKid{}, false
}

// ValidCredentialKid reports whether kid matches the OSEP-0025 kid grammar.
func ValidCredentialKid(kid string) bool {
	_, ok := ParseCredentialKid(kid)
	return ok
}

// isLoopbackHost reports whether hostname is an allowed loopback host for
// plaintext http:// resolver endpoints.
func isLoopbackHost(hostname string) bool {
	switch strings.ToLower(strings.TrimSpace(hostname)) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// IsTCPResolverEndpoint reports whether endpoint uses a TCP transport
// (https:// or loopback http://) requiring ES512 caller authentication.
func IsTCPResolverEndpoint(endpoint string) bool {
	trimmed := strings.TrimSpace(endpoint)
	raw, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(raw.Scheme)
	return scheme == "https" || scheme == "http"
}

// CanonicalResolverAudience derives the deterministic JWT aud claim from a TCP
// resolver endpoint:
//
//	credential-resolver@<scheme>://<lowercase-host>[:<non-default-port>][<path-prefix>]
//
// Default ports (:443 for https, :80 for http), bare "/", and trailing slashes
// are omitted.
func CanonicalResolverAudience(endpoint string) (string, error) {
	trimmed := strings.TrimSpace(endpoint)
	if strings.ContainsAny(trimmed, "?#") {
		return "", fmt.Errorf("canonical audience: endpoint %q must not carry query or fragment", endpoint)
	}
	raw, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("canonical audience: parse %q: %w", endpoint, err)
	}
	scheme := strings.ToLower(raw.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("canonical audience: unsupported scheme %q", raw.Scheme)
	}
	if raw.User != nil {
		return "", fmt.Errorf("canonical audience: endpoint %q must not carry userinfo", endpoint)
	}
	if raw.RawQuery != "" || raw.ForceQuery || raw.Fragment != "" {
		return "", fmt.Errorf("canonical audience: endpoint %q must not carry query or fragment", endpoint)
	}
	host := strings.ToLower(raw.Hostname())
	if host == "" {
		return "", fmt.Errorf("canonical audience: empty host in %q", endpoint)
	}
	if scheme == "http" && !isLoopbackHost(host) {
		return "", fmt.Errorf("canonical audience: http endpoint %q must target loopback", endpoint)
	}
	port := raw.Port()
	var canonicalPort string
	if port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("canonical audience: invalid port %q in %q", port, endpoint)
		}
		omitPort := (scheme == "https" && portNum == 443) || (scheme == "http" && portNum == 80)
		if !omitPort {
			canonicalPort = strconv.Itoa(portNum)
		}
	}
	var authority string
	if canonicalPort != "" {
		authority = net.JoinHostPort(host, canonicalPort)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	} else {
		authority = host
	}
	escapedPath := raw.EscapedPath()
	if strings.Contains(strings.ToLower(escapedPath), "%2f") {
		return "", fmt.Errorf("canonical audience: endpoint %q path prefix must not contain encoded slashes", endpoint)
	}
	pathPrefix := strings.TrimRight(escapedPath, "/")
	return "credential-resolver@" + scheme + "://" + authority + pathPrefix, nil
}

// CredentialProvider supplies caller credentials for TCP resolver dials.
// Implementations must be safe for concurrent use.
type CredentialProvider interface {
	Credential(subject, audience string) (string, error)
}

type resolverJWTClaims struct {
	Iss string `json:"iss"`
	Aud string `json:"aud"`
	Sub string `json:"sub"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
	Jti string `json:"jti"`
}

func (c resolverJWTClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(c.Exp, 0)), nil
}

func (c resolverJWTClaims) GetIssuedAt() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(c.Iat, 0)), nil
}

func (c resolverJWTClaims) GetNotBefore() (*jwt.NumericDate, error) { return nil, nil }
func (c resolverJWTClaims) GetIssuer() (string, error)              { return c.Iss, nil }
func (c resolverJWTClaims) GetSubject() (string, error)             { return c.Sub, nil }
func (c resolverJWTClaims) GetAudience() (jwt.ClaimStrings, error) {
	return jwt.ClaimStrings{c.Aud}, nil
}

// mintResolverCredential signs one ES512 compact JWT via golang-jwt/v5, which
// uses Go stdlib crypto/ecdsa + crypto/rand.Reader and emits the RFC 7518
// fixed 132-byte IEEE P1363 signature (66B R || 66B S).
func mintResolverCredential(key *ecdsa.PrivateKey, kid, subject, audience string, iat, exp int64, jti string) (string, error) {
	if key == nil || key.Curve != elliptic.P521() {
		return "", fmt.Errorf("resolver credential: signing key must be ECDSA P-521")
	}
	if !ValidCredentialKid(kid) {
		return "", fmt.Errorf("resolver credential: kid %q does not match the platform identifier grammar", kid)
	}
	if subject == "" || audience == "" || jti == "" {
		return "", fmt.Errorf("resolver credential: subject, audience, and jti must be non-empty")
	}
	window := exp - iat
	if window <= 0 || window > int64(CredentialTTLMax.Seconds()) {
		return "", fmt.Errorf("resolver credential: exp-iat must be in (0, %d] seconds, got %d", int64(CredentialTTLMax.Seconds()), window)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodES512, resolverJWTClaims{
		Iss: CredentialIssuer,
		Aud: audience,
		Sub: subject,
		Iat: iat,
		Exp: exp,
		Jti: jti,
	})
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("resolver credential: ES512 sign: %w", err)
	}
	return signed, nil
}

// ECPublicKeyToJWK encodes a P-521 public key as an RFC 7517 public JWK via go-jose/v4.
func ECPublicKeyToJWK(pub *ecdsa.PublicKey, kid string) (map[string]string, error) {
	if pub == nil || pub.Curve != elliptic.P521() {
		return nil, fmt.Errorf("resolver credential: public key must be ECDSA P-521")
	}
	if !ValidCredentialKid(kid) {
		return nil, fmt.Errorf("resolver credential: kid %q does not match grammar", kid)
	}
	jwk := jose.JSONWebKey{
		Key:       pub,
		KeyID:     kid,
		Algorithm: string(jose.ES512),
		Use:       "sig",
	}
	raw, err := jwk.Public().MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("resolver credential: marshal JWK: %w", err)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func newCredentialJTI() (string, error) {
	buf := make([]byte, credentialJTIBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("resolver credential: jti entropy: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
