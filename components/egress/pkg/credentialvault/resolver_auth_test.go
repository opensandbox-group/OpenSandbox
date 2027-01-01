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
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
)

func testP521Key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	return key
}

func testP521PEM(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func testPoolCredentialProvider(t *testing.T) CredentialProvider {
	t.Helper()
	key := testP521Key(t)
	signer := &ResolverCredentialSigner{key: key, kid: "pool.test-pool.v1"}
	return newResolverCredentialManager(signer)
}

func writeTestSigningKeyDir(t *testing.T, key *ecdsa.PrivateKey, kid string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, constants.CredentialResolverSigningKeyFile)
	require.NoError(t, os.WriteFile(path, testP521PEM(t, key), 0o400))
	if kid != "" {
		kidPath := filepath.Join(dir, constants.CredentialResolverSigningKidFile)
		require.NoError(t, os.WriteFile(kidPath, []byte(kid), 0o400))
	}
	return dir
}

func TestKidGrammar(t *testing.T) {
	valid := []struct {
		kid   string
		kind  CredentialKidKind
		scope string
		sbx   string
		inc   string
		pool  string
		ver   string
	}{
		{
			kid:   "sbx.default.550e8400-e29b-41d4-a716-446655440000.a1b2c3d4",
			kind:  CredentialKidSidecar,
			scope: "default",
			sbx:   "550e8400-e29b-41d4-a716-446655440000",
			inc:   "a1b2c3d4",
		},
		{
			kid:   "sbx.docker.sbx-123.0123456789abcdef",
			kind:  CredentialKidSidecar,
			scope: "docker",
			sbx:   "sbx-123",
			inc:   "0123456789abcdef",
		},
		{
			kid:  "pool.pool-a.v1",
			kind: CredentialKidPool,
			pool: "pool-a",
			ver:  "v1",
		},
		{
			kid:  "pool.team.a.v42",
			kind: CredentialKidPool,
			pool: "team.a",
			ver:  "v42",
		},
		{
			kid:  "pool." + strings.Repeat("a", 253) + ".v1",
			kind: CredentialKidPool,
			pool: strings.Repeat("a", 253),
			ver:  "v1",
		},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.kid[:min(32, len(tc.kid))], func(t *testing.T) {
			parsed, ok := ParseCredentialKid(tc.kid)
			require.True(t, ok)
			require.Equal(t, tc.kind, parsed.Kind)
			require.Equal(t, tc.scope, parsed.Scope)
			require.Equal(t, tc.sbx, parsed.SandboxID)
			require.Equal(t, tc.inc, parsed.Incarnation)
			require.Equal(t, tc.pool, parsed.Pool)
			require.Equal(t, tc.ver, parsed.Version)
		})
	}

	invalid := []string{
		"",
		"pool-a:v1",
		"pool.pool-a.v0",
		"pool..v1",
		"pool.team..a.v1",
		"pool..team.v1",
		"pool.team..v1",
		"pool.-team.v1",
		"pool.team-.v1",
		"pool.Team.v1",
		"pool." + strings.Repeat("a", 254) + ".v1",
		"sbx.default.sbx1.short",             // incarnation < 8 chars
		"sbx.default.sbx1.0123456789abcdefg", // incarnation > 16 chars
		"sbx.default.SBX.a1b2c3d4",           // uppercase
		"sbx.default.sbx1.a1b2c3d4.extra",    // extra dot segment
		"sbx.default/../etc.a1b2c3d4",        // traversal
		"sbx.default.sbx%2f1.a1b2c3d4",       // encoded slash
	}
	for _, kid := range invalid {
		require.False(t, ValidCredentialKid(kid), "kid %q must be rejected", kid)
	}
}

func TestCanonicalResolverAudience(t *testing.T) {
	cases := []struct {
		endpoint string
		want     string
	}{
		{"https://resolver.internal", "credential-resolver@https://resolver.internal"},
		{"https://resolver.internal:443/", "credential-resolver@https://resolver.internal"},
		{"https://Resolver.Internal:443/egress/", "credential-resolver@https://resolver.internal/egress"},
		{"https://resolver.internal:8443/egress", "credential-resolver@https://resolver.internal:8443/egress"},
		{"http://127.0.0.1:9000", "credential-resolver@http://127.0.0.1:9000"},
		{"http://localhost:80/", "credential-resolver@http://localhost"},
		{"http://[::1]:80/api", "credential-resolver@http://[::1]/api"},
		{"http://[::1]:8080/api/", "credential-resolver@http://[::1]:8080/api"},
	}
	for _, tc := range cases {
		got, err := CanonicalResolverAudience(tc.endpoint)
		require.NoError(t, err, tc.endpoint)
		require.Equal(t, tc.want, got, tc.endpoint)
	}

	for _, bad := range []string{
		"unix:///run/spi.sock",
		"http://resolver.internal",
		"ftp://resolver.internal",
		"https:///nohost",
	} {
		_, err := CanonicalResolverAudience(bad)
		require.Error(t, err, bad)
	}
}

func TestES512MintAndVerifySignatureFormat(t *testing.T) {
	key := testP521Key(t)
	kid := "sbx.default.550e8400-e29b-41d4-a716-446655440000.a1b2c3d4e5f6"
	aud := "credential-resolver@https://resolver.internal"
	sub := "550e8400-e29b-41d4-a716-446655440000"

	jwtStr, err := mintResolverCredential(key, kid, sub, aud, 1790000000, 1790000900, "kX9sT2vZ8qLm4NpR6wYb3A")
	require.NoError(t, err)

	parts := strings.Split(jwtStr, ".")
	require.Len(t, parts, 3)

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var header map[string]any
	require.NoError(t, json.Unmarshal(headerBytes, &header))
	require.Equal(t, map[string]any{"alg": "ES512", "typ": "JWT", "kid": kid}, header)

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	require.Len(t, sigBytes, 132, "ES512 IEEE P1363 signature must be fixed 132 bytes")

	parsedTok, err := jwt.Parse(jwtStr, func(*jwt.Token) (any, error) {
		return &key.PublicKey, nil
	}, jwt.WithValidMethods([]string{CredentialAlgES512}), jwt.WithTimeFunc(func() time.Time { return time.Unix(1790000060, 0) }))
	require.NoError(t, err)
	require.True(t, parsedTok.Valid)

	// Reject TTL > 900s (15m).
	_, err = mintResolverCredential(key, kid, sub, aud, 1790000000, 1790000901, "jti")
	require.Error(t, err)
}

func TestLoadResolverCredentialSignerFileOnly(t *testing.T) {
	key := testP521Key(t)
	dir := writeTestSigningKeyDir(t, key, "pool.team.a.v2")

	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, dir)
	signer, err := LoadResolverCredentialSigner()
	require.NoError(t, err)
	require.NotNil(t, signer)
	require.Equal(t, "pool.team.a.v2", signer.Kid())

	// Missing kid file fails closed even if legacy OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID is set.
	noKidDir := writeTestSigningKeyDir(t, key, "")
	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, noKidDir)
	t.Setenv("OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID", "pool.team.a.v2")
	_, err = LoadResolverCredentialSigner()
	require.Error(t, err)

	// Sidecar kid matching OPENSANDBOX_EGRESS_SANDBOX_ID succeeds; mismatch fails.
	t.Setenv(constants.EnvSandboxID, "sbx-123")
	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, writeTestSigningKeyDir(t, key, "sbx.default.sbx-123.a1b2c3d4"))
	signer, err = LoadResolverCredentialSigner()
	require.NoError(t, err)
	require.NotNil(t, signer)

	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, writeTestSigningKeyDir(t, key, "sbx.default.other-sbx.a1b2c3d4"))
	_, err = LoadResolverCredentialSigner()
	require.Error(t, err)

	// Reject non-P-521 EC keys (e.g., P-256).
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	p256Dir := t.TempDir()
	p256DER, err := x509.MarshalPKCS8PrivateKey(p256)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(p256Dir, constants.CredentialResolverSigningKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p256DER}), 0o400))
	require.NoError(t, os.WriteFile(filepath.Join(p256Dir, constants.CredentialResolverSigningKidFile), []byte("pool.a.v1"), 0o400))
	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, p256Dir)
	_, err = LoadResolverCredentialSigner()
	require.Error(t, err)
	require.Contains(t, err.Error(), "want P-521")

	// Missing dir env returns nil, nil (unix:// and inline keep working).
	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, "")
	signer, err = LoadResolverCredentialSigner()
	require.NoError(t, err)
	require.Nil(t, signer)
}

func TestCredentialManagerLazyMintBackgroundRefreshLRUAndEviction(t *testing.T) {
	key := testP521Key(t)
	signer := &ResolverCredentialSigner{key: key, kid: "pool.pool-a.v1"}
	mgr := newResolverCredentialManagerWithCap(signer, 2)
	current := time.Unix(1790000000, 0)
	mgr.now = func() time.Time { return current }
	mgr.refreshDone = make(chan struct{}, 4)

	var mints atomic.Int32
	origMint := mgr.mint
	mgr.mint = func(subject, audience string, now time.Time) (string, error) {
		mints.Add(1)
		return origMint(subject, audience, now)
	}

	// Lazy: zero mints until first Credential call.
	require.Equal(t, int32(0), mints.Load())

	tok1, err := mgr.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.Equal(t, int32(1), mints.Load())

	// Cached hit before 12m does not re-mint.
	current = current.Add(11 * time.Minute)
	tok1Again, err := mgr.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.Equal(t, tok1, tok1Again)
	require.Equal(t, int32(1), mints.Load())

	// At 12m (80% TTL), returns still-valid cached token AND triggers background refresh.
	current = current.Add(1 * time.Minute)
	tokDuringOverlap, err := mgr.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.Equal(t, tok1, tokDuringOverlap)
	select {
	case <-mgr.refreshDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected background refresh to complete")
	}
	require.Equal(t, int32(2), mints.Load())

	tokRefreshed, err := mgr.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.NotEqual(t, tok1, tokRefreshed)

	// LRU eviction: cap=2, touch sbx-1 then add sbx-2 and sbx-3 -> sbx-2 evicted or sbx-1 evicted.
	_, err = mgr.Credential("sbx-2", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.Equal(t, 2, mgr.Len())
	// Touch sbx-1 so sbx-2 is least recently used.
	_, err = mgr.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	_, err = mgr.Credential("sbx-3", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.Equal(t, 2, mgr.Len())

	// Immediate eviction on subject teardown.
	mgr.EvictSubject("sbx-1")
	require.Equal(t, 1, mgr.Len())
	mgr.EvictSubject("sbx-3")
	require.Equal(t, 0, mgr.Len())
}

func TestVaultGateScopesSigningKeyToTCPEndpointsOnly(t *testing.T) {
	pol := testExchangePolicy(t)
	store := NewStore(nil, func() bool { return true })
	// Timeout configured, signing key NOT ready.
	store.SetResolverConfig(ResolverConfig{TimeoutConfigured: true, SigningKeyReady: false})

	// unix:// exchange vault MUST succeed without a signing key.
	_, err := store.Create(testExchangeVaultRequest(), pol)
	require.NoError(t, err)

	// https:// exchange vault MUST fail closed without a signing key.
	tcpStore := NewStore(nil, func() bool { return true })
	tcpStore.SetResolverConfig(ResolverConfig{TimeoutConfigured: true, SigningKeyReady: false})
	httpsReq := CreateRequest{
		Credentials: []Credential{{
			Name:   "corp-resolver",
			Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "https://resolver.internal"}),
		}},
		Bindings: []Binding{{
			Name:  "internal-api",
			Match: Match{Schemes: []string{"https"}, Hosts: []string{"api.internal.example.com"}, Paths: []string{"/*"}},
			Auth:  Auth{Credential: "corp-resolver"},
		}},
	}
	_, err = tcpStore.Create(httpsReq, pol)
	require.ErrorContains(t, err, "ES512 resolver caller-auth signing key")

	// Loopback http:// exchange vault ALSO requires the signing key.
	loopbackReq := CreateRequest{
		Credentials: []Credential{{
			Name:   "local-resolver",
			Source: mustMarshal(map[string]string{"type": "exchange", "endpoint": "http://127.0.0.1:9000"}),
		}},
		Bindings: []Binding{{
			Name:  "internal-api",
			Match: Match{Schemes: []string{"https"}, Hosts: []string{"api.internal.example.com"}, Paths: []string{"/*"}},
			Auth:  Auth{Credential: "local-resolver"},
		}},
	}
	_, err = tcpStore.Create(loopbackReq, pol)
	require.ErrorContains(t, err, "ES512 resolver caller-auth signing key")

	// Once SigningKeyReady=true, both https:// and loopback http:// succeed.
	tcpStore.SetResolverConfig(ResolverConfig{TimeoutConfigured: true, SigningKeyReady: true})
	_, err = tcpStore.Create(loopbackReq, pol)
	require.NoError(t, err)
}

func TestLoopbackHTTPAttachesCallerCredentialAndRecords401AsCallerAuthRejected(t *testing.T) {
	key := testP521Key(t)
	kid := "pool.pool-a.v1"
	signer := &ResolverCredentialSigner{key: key, kid: kid}
	provider := newResolverCredentialManager(signer)

	var gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get(EgressCredentialHeader)
		if gotHeader == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/reject/resolve" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"headers":{"x-ok":"1"}}`))
	}))
	defer server.Close()

	// Happy path over loopback http://
	client, err := NewResolverClient(ResolverClientOptions{
		Endpoint:           server.URL,
		Timeout:            2 * time.Second,
		MaxConcurrency:     1,
		CredentialProvider: provider,
	})
	require.NoError(t, err)
	decision, err := client.Resolve(context.Background(), resolverTestInput())
	require.NoError(t, err)
	require.Equal(t, "1", decision.Headers["x-ok"])
	require.NotEmpty(t, gotHeader)
	parts := strings.Split(gotHeader, ".")
	require.Len(t, parts, 3)

	// 401 maps to ResolverCallerAuthRejected and ResolveHandler audits caller_auth_rejected.
	rejectClient, err := NewResolverClient(ResolverClientOptions{
		Endpoint:           server.URL + "/reject",
		Timeout:            2 * time.Second,
		MaxConcurrency:     1,
		CredentialProvider: provider,
	})
	require.NoError(t, err)
	_, err = rejectClient.Resolve(context.Background(), resolverTestInput())
	requireKind(t, err, ResolverCallerAuthRejected)

	status, _, outcome := resolveFailureResponse(err)
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, telemetry.ResolutionOutcomeCallerAuthRejected, outcome)
	_ = fmt.Sprintf("verified %s", outcome)
}

func TestResolverAuthVectorsContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "resolver_auth_vectors.json"))
	require.NoError(t, err)
	var vf struct {
		Contract struct {
			Header            string `json:"header"`
			Alg               string `json:"alg"`
			Issuer            string `json:"issuer"`
			TTLMaxSeconds     int    `json:"ttl_max_seconds"`
			LeewaySeconds     int    `json:"leeway_seconds"`
			SignatureBytes    int    `json:"signature_bytes"`
			SidecarKidPattern string `json:"sidecar_kid_pattern"`
			PoolKidPattern    string `json:"pool_kid_pattern"`
			MaxPoolNameLength int    `json:"max_pool_name_length"`
		} `json:"contract"`
		AudienceCases []struct {
			Endpoint string `json:"endpoint"`
			Expected string `json:"expected"`
		} `json:"audience_cases"`
		Keys            map[string]json.RawMessage `json:"keys"`
		PositiveVectors []struct {
			Name       string `json:"name"`
			Credential string `json:"credential"`
			Kid        string `json:"kid"`
			Now        int64  `json:"now"`
		} `json:"positive_vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &vf))
	require.Equal(t, EgressCredentialHeader, vf.Contract.Header)
	require.Equal(t, CredentialAlgES512, vf.Contract.Alg)
	require.Equal(t, CredentialIssuer, vf.Contract.Issuer)
	require.Equal(t, int(CredentialTTLMax.Seconds()), vf.Contract.TTLMaxSeconds)
	require.Equal(t, int(CredentialLeeway.Seconds()), vf.Contract.LeewaySeconds)
	require.Equal(t, es512SigBytes, vf.Contract.SignatureBytes)
	require.Equal(t, SidecarKidPattern, vf.Contract.SidecarKidPattern)
	require.Equal(t, PoolKidPattern, vf.Contract.PoolKidPattern)
	require.Equal(t, maxPoolKidNameLen, vf.Contract.MaxPoolNameLength)

	for _, ac := range vf.AudienceCases {
		got, err := CanonicalResolverAudience(ac.Endpoint)
		require.NoError(t, err, ac.Endpoint)
		require.Equal(t, ac.Expected, got, ac.Endpoint)
	}
	for _, pv := range vf.PositiveVectors {
		require.True(t, ValidCredentialKid(pv.Kid), pv.Name)
		jwkRaw, ok := vf.Keys[pv.Kid]
		require.True(t, ok, pv.Name)
		pubKey := parseTestP521PublicJWK(t, jwkRaw, pv.Name)
		parsed, err := jwt.Parse(pv.Credential, func(*jwt.Token) (any, error) {
			return pubKey, nil
		},
			jwt.WithValidMethods([]string{CredentialAlgES512}),
			jwt.WithoutClaimsValidation(),
		)
		require.NoError(t, err, pv.Name)
		require.True(t, parsed.Valid, pv.Name)
		claims, ok := parsed.Claims.(jwt.MapClaims)
		require.True(t, ok, pv.Name)
		exp, ok := claims["exp"].(float64)
		require.True(t, ok, pv.Name)
		require.LessOrEqual(t, pv.Now, int64(exp)+int64(CredentialLeeway.Seconds()), pv.Name)
	}

	// Reject userinfo, query, and fragment in CanonicalResolverAudience.
	for _, bad := range []string{
		"https://user:pass@resolver.internal",
		"https://resolver.internal/resolve?foo=bar",
		"https://resolver.internal/?",
		"https://resolver.internal#frag",
	} {
		_, err := CanonicalResolverAudience(bad)
		require.Error(t, err, bad)
	}
}

func parseTestP521PublicJWK(t *testing.T, raw []byte, label string) *ecdsa.PublicKey {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc), label)
	require.NotContains(t, doc, "d", label)
	require.Equal(t, "EC", doc["kty"], label)
	require.Equal(t, "P-521", doc["crv"], label)
	xStr, _ := doc["x"].(string)
	yStr, _ := doc["y"].(string)
	xBytes, err := base64.RawURLEncoding.DecodeString(xStr)
	require.NoError(t, err, label)
	yBytes, err := base64.RawURLEncoding.DecodeString(yStr)
	require.NoError(t, err, label)
	require.Len(t, xBytes, es512CoordBytes, label)
	require.Len(t, yBytes, es512CoordBytes, label)
	uncompressed := make([]byte, 1+2*es512CoordBytes)
	uncompressed[0] = 0x04
	copy(uncompressed[1:1+es512CoordBytes], xBytes)
	copy(uncompressed[1+es512CoordBytes:], yBytes)
	_, err = ecdh.P521().NewPublicKey(uncompressed)
	require.NoError(t, err, label)
	return &ecdsa.PublicKey{
		Curve: elliptic.P521(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}
}

func TestLazyDefaultCredentialProviderRotationEvictionAndEpochPruning(t *testing.T) {
	resetDefaultResolverCredentialProvider()
	t.Cleanup(resetDefaultResolverCredentialProvider)

	dir := t.TempDir()
	key1 := testP521Key(t)
	key2 := testP521Key(t)
	kid1 := "pool.pool-a.v1"
	kid2 := "pool.pool-a.v2"

	s1 := &ResolverCredentialSigner{key: key1, kid: kid1}
	s2 := &ResolverCredentialSigner{key: key2, kid: kid2}
	require.NotEqual(t, s1.fingerprint(), s2.fingerprint())

	writeKey := func(k *ecdsa.PrivateKey, kid string) {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		require.NoError(t, err)
		tmp := filepath.Join(dir, ".signing.key.tmp")
		require.NoError(t, os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o400))
		require.NoError(t, os.Rename(tmp, filepath.Join(dir, constants.CredentialResolverSigningKeyFile)))
		tmpKid := filepath.Join(dir, ".kid.tmp")
		require.NoError(t, os.WriteFile(tmpKid, []byte(kid+"\n"), 0o400))
		require.NoError(t, os.Rename(tmpKid, filepath.Join(dir, constants.CredentialResolverSigningKidFile)))
	}

	writeKey(key1, kid1)
	t.Setenv(constants.EnvCredentialResolverSigningKeyDir, dir)
	t.Setenv(constants.EnvSandboxID, "")

	provider := defaultResolverCredentialProvider()
	tok1, err := provider.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	tok1Cached, err := provider.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.Equal(t, tok1, tok1Cached)

	// EvictDefaultResolverCredentialSubject drops cached JWT and prunes evictEpoch.
	EvictDefaultResolverCredentialSubject("sbx-1")
	processDefaultCredentialProvider.mu.Lock()
	mgr := processDefaultCredentialProvider.manager
	processDefaultCredentialProvider.mu.Unlock()
	require.NotNil(t, mgr)
	require.Equal(t, 0, mgr.Len())
	mgr.mu.Lock()
	require.Empty(t, mgr.evictEpoch)
	mgr.mu.Unlock()

	tokAfterEvict, err := provider.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.NotEqual(t, tok1, tokAfterEvict)

	// Atomic file swap triggers automatic reload and swaps manager to kid2.
	writeKey(key2, kid2)
	tok2, err := provider.Credential("sbx-1", "credential-resolver@https://r1.internal")
	require.NoError(t, err)
	require.NotEqual(t, tokAfterEvict, tok2)

	headerPart := strings.Split(tok2, ".")[0]
	headerBytes, err := base64.RawURLEncoding.DecodeString(headerPart)
	require.NoError(t, err)
	require.Contains(t, string(headerBytes), kid2)
}

// TestLiveExternalResolverLoop exercises the real Go egress signing + resolve
// path against an external Python CredentialVaultCallerAuth resolver and live
// HTTPS JWKS server when OPENSANDBOX_LIVE_RESOLVER_URL is set.
func TestLiveExternalResolverLoop(t *testing.T) {
	liveURL := strings.TrimSpace(os.Getenv("OPENSANDBOX_LIVE_RESOLVER_URL"))
	if liveURL == "" {
		t.Skip("set OPENSANDBOX_LIVE_RESOLVER_URL to run live 3-party resolver integration")
	}
	resetDefaultResolverCredentialProvider()
	t.Cleanup(resetDefaultResolverCredentialProvider)

	signer, err := LoadResolverCredentialSigner()
	require.NoError(t, err)
	require.NotNil(t, signer, "signing key directory must be provisioned for live TCP resolve")

	subject := strings.TrimSpace(os.Getenv(constants.EnvSandboxID))
	if subject == "" {
		subject = "sbx-live-e2e"
	}
	expect := strings.TrimSpace(os.Getenv("OPENSANDBOX_LIVE_EXPECT"))
	if expect == "" {
		expect = "ok"
	}

	// Leave CredentialProvider nil so NewResolverClient exercises the real
	// process default lazyDefaultCredentialProvider on TCP dials.
	client, err := NewResolverClient(ResolverClientOptions{
		Endpoint:       liveURL,
		Timeout:        5 * time.Second,
		MaxConcurrency: 2,
	})
	require.NoError(t, err)

	input := resolverTestInput()
	input.Subject = subject
	decision, err := client.Resolve(context.Background(), input)
	if expect == "caller_auth_rejected" {
		requireKind(t, err, ResolverCallerAuthRejected)
		status, _, outcome := resolveFailureResponse(err)
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Equal(t, telemetry.ResolutionOutcomeCallerAuthRejected, outcome)
		return
	}
	require.NoError(t, err)
	require.Equal(t, subject, decision.Headers["x-verified-subject"])
	require.Equal(t, signer.Kid(), decision.Headers["x-verified-kid"])
}

func TestLoadSignerRetriesOnConcurrentDirectoryGenerationSwap(t *testing.T) {
	key1 := testP521Key(t)
	key2 := testP521Key(t)
	der1, err := x509.MarshalPKCS8PrivateKey(key1)
	require.NoError(t, err)
	der2, err := x509.MarshalPKCS8PrivateKey(key2)
	require.NoError(t, err)
	pem1 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der1})
	pem2 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der2})

	getenv := func(k string) string {
		if k == constants.EnvCredentialResolverSigningKeyDir {
			return "/run/signing"
		}
		return ""
	}

	// Simulate an atomic directory switch between reading signing.key (gen1)
	// and reading kid (gen2) on the first attempt, settling on gen2 on retry.
	gen := 1
	readFile := func(path string) ([]byte, error) {
		if strings.HasSuffix(path, constants.CredentialResolverSigningKeyFile) {
			if gen == 1 {
				gen = 2 // rotation happens right after signing.key is read!
				return pem1, nil
			}
			return pem2, nil
		}
		if gen == 1 {
			return []byte("pool.pool-a.v1\n"), nil
		}
		return []byte("pool.pool-a.v2\n"), nil
	}
	snapshot := func(_, _, _ string) signerDirSnapshot {
		return signerDirSnapshot{dataTarget: fmt.Sprintf("..2026_gen_%d", gen)}
	}

	signer, err := loadResolverCredentialSignerWithGen(getenv, readFile, snapshot)
	require.NoError(t, err)
	require.NotNil(t, signer)
	require.Equal(t, "pool.pool-a.v2", signer.Kid())
	require.True(t, signer.key.PublicKey.Equal(&key2.PublicKey), "must pair v2 private key with v2 kid, never v1+v2")

	// Continuous rotation past max attempts fails closed instead of returning a torn signer.
	tick := 0
	alwaysChanging := func(_, _, _ string) signerDirSnapshot {
		tick++
		return signerDirSnapshot{dataTarget: fmt.Sprintf("..gen_%d", tick)}
	}
	_, err = loadResolverCredentialSignerWithGen(getenv, func(path string) ([]byte, error) {
		if strings.HasSuffix(path, constants.CredentialResolverSigningKeyFile) {
			return pem1, nil
		}
		return []byte("pool.pool-a.v2\n"), nil
	}, alwaysChanging)
	require.ErrorContains(t, err, "rotated concurrently")
}
