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

// Package resolverauth implements OSEP-0025 Credential Vault resolver caller
// authentication (ES512 verification + bounded RFC 7517 JWKS caching).
//
// Primary entry point: NewCredentialVaultCallerAuth — one instance per
// resolver process, one VerifyCaller call per resolve request.
package resolverauth

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	CredentialHeader  = "OpenSandbox-Egress-Credential"
	DefaultIssuer     = "opensandbox"
	AlgES512          = "ES512"
	TypJWT            = "JWT"
	LeewaySeconds     = 30
	Leeway            = LeewaySeconds * time.Second
	TTLMaxSeconds     = 900
	TTLMax            = TTLMaxSeconds * time.Second
	MaxPoolNameLen    = 253
	SidecarKidPattern = `^sbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})$`
	PoolKidPattern    = `^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$`
)

// Stable VerifyError reason codes aligned across all OpenSandbox SDKs.
const (
	ErrCodeAlgPinned        = "alg_pinned"
	ErrCodeTypInvalid       = "typ_invalid"
	ErrCodeKidMissing       = "kid_missing"
	ErrCodeKidGrammar       = "kid_grammar"
	ErrCodeHeaderParameter  = "header_parameter"
	ErrCodeAudience         = "audience"
	ErrCodeKidScopeMismatch = "kid_scope_mismatch"
	ErrCodePoolNotAllowed   = "pool_not_allowed"
	ErrCodeUnknownKid       = "unknown_kid"
	ErrCodeIssuer           = "issuer"
	ErrCodeSignature        = "signature"
	ErrCodeWindow           = "window"
	ErrCodeExpired          = "expired"
	ErrCodeIatFuture        = "iat_future"
	ErrCodeJTIMissing       = "jti_missing"
	ErrCodeSubjectMismatch  = "subject_mismatch"
)

var (
	sidecarKidRe = regexp.MustCompile(SidecarKidPattern)
	poolKidRe    = regexp.MustCompile(PoolKidPattern)
)

// KidKind distinguishes Sidecar keys from Fast Sandbox pool keys.
type KidKind string

const (
	KidKindSidecar KidKind = "sidecar"
	KidKindPool    KidKind = "pool"
)

// ParsedKid holds the validated components of an OSEP-0025 kid.
type ParsedKid struct {
	Kind        KidKind
	Raw         string
	Scope       string
	SandboxID   string
	Incarnation string
	Pool        string
	Version     string
}

// ParseKid validates and parses an OSEP-0025 kid locally before any HTTP call.
func ParseKid(kid string) (ParsedKid, bool) {
	if m := sidecarKidRe.FindStringSubmatch(kid); m != nil {
		return ParsedKid{Kind: KidKindSidecar, Raw: kid, Scope: m[1], SandboxID: m[2], Incarnation: m[3]}, true
	}
	if m := poolKidRe.FindStringSubmatch(kid); m != nil && len(m[1]) <= MaxPoolNameLen {
		return ParsedKid{Kind: KidKindPool, Raw: kid, Pool: m[1], Version: "v" + m[2]}, true
	}
	return ParsedKid{}, false
}

// IsValidKid reports whether kid matches the OSEP-0025 kid grammar.
func IsValidKid(kid string) bool {
	_, ok := ParseKid(kid)
	return ok
}

// CanonicalResolverAudience derives the deterministic OSEP-0025 aud claim from
// a TCP resolver endpoint URI.
func CanonicalResolverAudience(endpoint string) (string, error) {
	raw, err := url.Parse(strings.TrimSpace(endpoint))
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
	if scheme == "http" && host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return "", fmt.Errorf("canonical audience: http endpoint %q must target loopback", endpoint)
	}
	var canonicalPort string
	if port := raw.Port(); port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("canonical audience: invalid port %q in %q", port, endpoint)
		}
		if !((scheme == "https" && portNum == 443) || (scheme == "http" && portNum == 80)) {
			canonicalPort = strconv.Itoa(portNum)
		}
	}
	authority := host
	if canonicalPort != "" {
		authority = net.JoinHostPort(host, canonicalPort)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	return "credential-resolver@" + scheme + "://" + authority + strings.TrimRight(raw.EscapedPath(), "/"), nil
}

// VerifyError indicates a caller credential failed verification (map to HTTP 401).
type VerifyError struct {
	Code   string
	Detail string
	Err    error
}

func (e *VerifyError) Error() string {
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

func (e *VerifyError) Unwrap() error { return e.Err }

func verifyErr(code, detail string, err error) *VerifyError {
	return &VerifyError{Code: code, Detail: detail, Err: err}
}

// VerifierConfig holds resolver-side verification policy.
type VerifierConfig struct {
	JWKSBase         string
	ExpectedIssuer   string
	ExpectedAudience string
	AllowedPools     []string // nil allows any pool; non-nil restricts to listed pools
	AllowedAlgs      []string // defaults to [AlgES512]
}

type normalizedConfig struct {
	jwksBase         string
	expectedIssuer   string
	expectedAudience string
	allowedPools     map[string]struct{}
	allowedAlgs      map[string]struct{}
	allowedAlgsList  []string
}

func normalizeVerifierConfig(cfg VerifierConfig) (normalizedConfig, error) {
	issuer := cfg.ExpectedIssuer
	if issuer == "" {
		issuer = DefaultIssuer
	}
	algs := cfg.AllowedAlgs
	if len(algs) == 0 {
		algs = []string{AlgES512}
	}
	algSet := make(map[string]struct{}, len(algs))
	algList := make([]string, 0, len(algs))
	for _, alg := range algs {
		if alg != AlgES512 {
			return normalizedConfig{}, fmt.Errorf("allowed_algs must be a non-empty subset of [%s], got %q", AlgES512, alg)
		}
		if _, dup := algSet[alg]; !dup {
			algSet[alg] = struct{}{}
			algList = append(algList, alg)
		}
	}
	var poolSet map[string]struct{}
	if cfg.AllowedPools != nil {
		poolSet = make(map[string]struct{}, len(cfg.AllowedPools))
		for _, p := range cfg.AllowedPools {
			poolSet[p] = struct{}{}
		}
	}
	return normalizedConfig{
		jwksBase:         cfg.JWKSBase,
		expectedIssuer:   issuer,
		expectedAudience: cfg.ExpectedAudience,
		allowedPools:     poolSet,
		allowedAlgs:      algSet,
		allowedAlgsList:  algList,
	}, nil
}

// PrecheckCredentialHeader validates the unverified JWS header and kid scope
// locally before any JWKS HTTP fetch.
func PrecheckCredentialHeader(credential, documentSubject string, cfg VerifierConfig) (string, ParsedKid, error) {
	norm, err := normalizeVerifierConfig(cfg)
	if err != nil {
		return "", ParsedKid{}, verifyErr(ErrCodeAlgPinned, err.Error(), err)
	}
	return precheckHeader(credential, documentSubject, norm)
}

func precheckHeader(credential, documentSubject string, cfg normalizedConfig) (string, ParsedKid, error) {
	unverified, _, err := jwt.NewParser(jwt.WithJSONNumber()).ParseUnverified(credential, jwt.MapClaims{})
	if err != nil || unverified == nil {
		return "", ParsedKid{}, verifyErr(ErrCodeSignature, "credential header is not decodable", err)
	}
	header := unverified.Header

	alg, ok := header["alg"].(string)
	if !ok {
		return "", ParsedKid{}, verifyErr(ErrCodeAlgPinned, "alg header is missing or not a string", nil)
	}
	if _, allowed := cfg.allowedAlgs[alg]; !allowed {
		return "", ParsedKid{}, verifyErr(ErrCodeAlgPinned, fmt.Sprintf("alg %q is not in allowed_algs", alg), nil)
	}
	if rawTyp, hasTyp := header["typ"]; hasTyp && rawTyp != nil {
		if typ, ok := rawTyp.(string); !ok || typ != TypJWT {
			return "", ParsedKid{}, verifyErr(ErrCodeTypInvalid, fmt.Sprintf("typ %v is not %s", rawTyp, TypJWT), nil)
		}
	}
	kid, ok := header["kid"].(string)
	if !ok || kid == "" {
		return "", ParsedKid{}, verifyErr(ErrCodeKidMissing, "header carries no kid", nil)
	}
	parsedKid, valid := ParseKid(kid)
	if !valid {
		return "", ParsedKid{}, verifyErr(ErrCodeKidGrammar, "kid does not match the platform identifier grammar", nil)
	}

	var unexpected []string
	for k := range header {
		if k != "alg" && k != "kid" && k != "typ" {
			unexpected = append(unexpected, k)
		}
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		return "", ParsedKid{}, verifyErr(ErrCodeHeaderParameter, fmt.Sprintf("unexpected header parameters: %v", unexpected), nil)
	}
	if cfg.expectedAudience == "" {
		return "", ParsedKid{}, verifyErr(ErrCodeAudience, "expected_audience is not configured", nil)
	}
	if err := checkKidScope(parsedKid, documentSubject, cfg.allowedPools); err != nil {
		return "", ParsedKid{}, err
	}
	return alg, parsedKid, nil
}

func checkKidScope(parsed ParsedKid, subject string, allowedPools map[string]struct{}) error {
	if parsed.Kind == KidKindSidecar && parsed.SandboxID != subject {
		return verifyErr(ErrCodeKidScopeMismatch, fmt.Sprintf("sidecar kid sandboxId %q != subject %q", parsed.SandboxID, subject), nil)
	}
	if parsed.Kind == KidKindPool && allowedPools != nil {
		if _, ok := allowedPools[parsed.Pool]; !ok {
			return verifyErr(ErrCodePoolNotAllowed, fmt.Sprintf("pool %q is not in allowed_pools", parsed.Pool), nil)
		}
	}
	return nil
}

const p521CoordBytes = 66 // ceil(521 / 8) per RFC 7518 Section 6.2.1.2

type ecPublicJWKFields struct {
	Kty string          `json:"kty"`
	Crv string          `json:"crv"`
	Use string          `json:"use"`
	Alg string          `json:"alg"`
	Kid string          `json:"kid"`
	X   string          `json:"x"`
	Y   string          `json:"y"`
	D   json.RawMessage `json:"d"`
}

func parsePublicECP521JWK(jwkRaw []byte) (*ecdsa.PublicKey, ecPublicJWKFields, error) {
	trimmed := bytes.TrimSpace(jwkRaw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, ecPublicJWKFields{}, errors.New("JWK must be a JSON object")
	}
	var meta ecPublicJWKFields
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return nil, ecPublicJWKFields{}, err
	}
	if len(meta.D) > 0 {
		return nil, meta, errors.New("public JWK must not carry private coordinate d")
	}
	if meta.Kty != "EC" || meta.Crv != "P-521" {
		return nil, meta, errors.New("JWK must be an EC P-521 key")
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(meta.X)
	if err != nil || len(xBytes) != p521CoordBytes {
		return nil, meta, errors.New("JWK x coordinate must be 66-byte unpadded base64url")
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(meta.Y)
	if err != nil || len(yBytes) != p521CoordBytes {
		return nil, meta, errors.New("JWK y coordinate must be 66-byte unpadded base64url")
	}
	// Validate curve membership and coordinate bounds via Go 1.20 crypto/ecdh.
	uncompressed := make([]byte, 1+2*p521CoordBytes)
	uncompressed[0] = 0x04
	copy(uncompressed[1:1+p521CoordBytes], xBytes)
	copy(uncompressed[1+p521CoordBytes:], yBytes)
	if _, err := ecdh.P521().NewPublicKey(uncompressed); err != nil {
		return nil, meta, fmt.Errorf("JWK point is not valid on P-521: %w", err)
	}
	pub := &ecdsa.PublicKey{
		Curve: elliptic.P521(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}
	return pub, meta, nil
}

func loadPublicECP521JWK(jwkRaw []byte, expectedKid, expectedAlg string) (*ecdsa.PublicKey, error) {
	if len(bytes.TrimSpace(jwkRaw)) == 0 {
		return nil, verifyErr(ErrCodeUnknownKid, fmt.Sprintf("kid %q absent from JWKS", expectedKid), nil)
	}
	pub, meta, err := parsePublicECP521JWK(jwkRaw)
	if err != nil {
		return nil, verifyErr(ErrCodeUnknownKid, err.Error(), err)
	}
	if meta.Use != "sig" || meta.Alg != expectedAlg || meta.Kid != expectedKid {
		return nil, verifyErr(ErrCodeUnknownKid, "JWK does not match EC/P-521/sig and header alg/kid", nil)
	}
	return pub, nil
}

// VerifyCredential verifies one OpenSandbox-Egress-Credential ES512 compact JWT
// against a single RFC 7517 public JWK JSON object.
func VerifyCredential(credential string, jwkRaw []byte, documentSubject string, cfg VerifierConfig, now time.Time) (string, error) {
	norm, err := normalizeVerifierConfig(cfg)
	if err != nil {
		return "", verifyErr(ErrCodeAlgPinned, err.Error(), err)
	}
	return verifyCredential(credential, jwkRaw, documentSubject, norm, now)
}

func verifyCredential(credential string, jwkRaw []byte, documentSubject string, cfg normalizedConfig, now time.Time) (string, error) {
	alg, parsedKid, err := precheckHeader(credential, documentSubject, cfg)
	if err != nil {
		return "", err
	}
	pubKey, err := loadPublicECP521JWK(jwkRaw, parsedKid.Raw, alg)
	if err != nil {
		return "", err
	}

	claims := jwt.MapClaims{}
	// Delegate RFC 7518 132-byte IEEE P1363 ES512 verification (rejects DER),
	// algorithm pinning, issuer, and exp/iat leeway checks to golang-jwt/jwt/v5.
	parser := jwt.NewParser(
		jwt.WithValidMethods(cfg.allowedAlgsList),
		jwt.WithIssuer(cfg.expectedIssuer),
		jwt.WithJSONNumber(),
		jwt.WithoutClaimsValidation(),
	)
	token, err := parser.ParseWithClaims(credential, claims, func(t *jwt.Token) (interface{}, error) {
		if t.Method == nil || t.Method.Alg() != alg {
			return nil, verifyErr(ErrCodeAlgPinned, "token alg mismatch", nil)
		}
		return pubKey, nil
	})
	if err != nil {
		var ve *VerifyError
		if errors.As(err, &ve) {
			return "", ve
		}
		return "", verifyErr(ErrCodeSignature, err.Error(), err)
	}
	if token == nil || !token.Valid {
		return "", verifyErr(ErrCodeSignature, "token is not valid", nil)
	}

	if iss, ok := claims["iss"].(string); !ok || iss != cfg.expectedIssuer {
		return "", verifyErr(ErrCodeIssuer, "iss claim does not match expected_issuer", nil)
	}
	if aud, ok := claims["aud"].(string); !ok || aud != cfg.expectedAudience {
		return "", verifyErr(ErrCodeAudience, "aud must match expected_audience exactly", nil)
	}
	iat, iatOK := strictInt64(claims["iat"])
	exp, expOK := strictInt64(claims["exp"])
	if !iatOK || !expOK || exp-iat <= 0 || exp-iat > TTLMaxSeconds {
		return "", verifyErr(ErrCodeWindow, fmt.Sprintf("iat/exp must be integer seconds with exp-iat in (0, %d]", TTLMaxSeconds), nil)
	}
	nowSec := now.Unix()
	if nowSec > exp+LeewaySeconds {
		return "", verifyErr(ErrCodeExpired, fmt.Sprintf("now %d > exp %d + %ds", nowSec, exp, LeewaySeconds), nil)
	}
	if iat > nowSec+LeewaySeconds {
		return "", verifyErr(ErrCodeIatFuture, fmt.Sprintf("iat %d is more than %ds in the future", iat, LeewaySeconds), nil)
	}
	if jti, ok := claims["jti"].(string); !ok || jti == "" {
		return "", verifyErr(ErrCodeJTIMissing, "jti claim must be a non-empty string", nil)
	}
	sub, ok := claims["sub"].(string)
	if !ok || sub == "" || sub != documentSubject {
		return "", verifyErr(ErrCodeSubjectMismatch, "JWT sub does not equal the resolve document subject", nil)
	}
	if err := checkKidScope(parsedKid, sub, cfg.allowedPools); err != nil {
		return "", err
	}
	return sub, nil
}

func strictInt64(v interface{}) (int64, bool) {
	num, ok := v.(json.Number)
	if !ok || strings.ContainsAny(num.String(), ".eE") {
		return 0, false
	}
	parsed, err := strconv.ParseInt(num.String(), 10, 64)
	return parsed, err == nil
}
