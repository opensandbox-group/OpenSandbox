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

package resolverauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type sharedVectors struct {
	Contract struct {
		Header            string `json:"header"`
		Issuer            string `json:"issuer"`
		TTLMaxSeconds     int    `json:"ttl_max_seconds"`
		LeewaySeconds     int    `json:"leeway_seconds"`
		MaxPoolNameLength int    `json:"max_pool_name_length"`
	} `json:"contract"`
	AudienceCases []struct {
		Endpoint string `json:"endpoint"`
		Expected string `json:"expected"`
	} `json:"audience_cases"`
	InvalidAudienceCases []string `json:"invalid_audience_cases"`
	KidCases             struct {
		Valid   []string `json:"valid"`
		Invalid []string `json:"invalid"`
	} `json:"kid_cases"`
	Keys            map[string]json.RawMessage `json:"keys"`
	PositiveVectors []struct {
		Name            string   `json:"name"`
		Credential      string   `json:"credential"`
		Kid             string   `json:"kid"`
		DocumentSubject string   `json:"document_subject"`
		ExpectedIssuer  string   `json:"expected_issuer"`
		ExpectedAud     string   `json:"expected_aud"`
		AllowedPools    []string `json:"allowed_pools"`
		Now             int64    `json:"now"`
	} `json:"positive_vectors"`
	NegativeVectors []struct {
		Name            string          `json:"name"`
		Credential      string          `json:"credential"`
		Kid             string          `json:"kid"`
		DocumentSubject string          `json:"document_subject"`
		ExpectedIssuer  string          `json:"expected_issuer"`
		ExpectedAud     string          `json:"expected_aud"`
		AllowedPools    []string        `json:"allowed_pools"`
		OverrideJWK     json.RawMessage `json:"override_jwk"`
		Now             int64           `json:"now"`
		ExpectedError   string          `json:"expected_error"`
		Precheck        bool            `json:"precheck"`
	} `json:"negative_vectors"`
}

func loadSharedVectors(t *testing.T) sharedVectors {
	t.Helper()
	p := filepath.Join("..", "..", "..", "..", "components", "egress", "pkg", "credentialvault", "testdata", "resolver_auth_vectors.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read shared vectors: %v", err)
	}
	var v sharedVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal shared vectors: %v", err)
	}
	return v
}

func mintES512(t *testing.T, key *ecdsa.PrivateKey, kid, aud string, ts int64) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodES512, jwt.MapClaims{
		"iss": DefaultIssuer, "aud": aud, "sub": "sbx-1", "iat": ts - 10, "exp": ts + 890, "jti": "n1",
	})
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign ES512: %v", err)
	}
	return signed
}

func pubJWKJSON(t *testing.T, key *ecdsa.PrivateKey, kid string) string {
	t.Helper()
	xBuf := make([]byte, p521CoordBytes)
	yBuf := make([]byte, p521CoordBytes)
	key.PublicKey.X.FillBytes(xBuf)
	key.PublicKey.Y.FillBytes(yBuf)
	b, err := json.Marshal(struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		Kid string `json:"kid"`
		Use string `json:"use"`
		Alg string `json:"alg"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}{
		Kty: "EC",
		Crv: "P-521",
		Kid: kid,
		Use: "sig",
		Alg: AlgES512,
		X:   base64.RawURLEncoding.EncodeToString(xBuf),
		Y:   base64.RawURLEncoding.EncodeToString(yBuf),
	})
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}
	return string(b)
}

func assertVerifyErrCode(t *testing.T, name string, err error, want string) {
	t.Helper()
	var ve *VerifyError
	if !errors.As(err, &ve) || ve.Code != want {
		t.Fatalf("%s: got %v, want VerifyError(%q)", name, err, want)
	}
}

func TestSharedCrossLanguageVectors(t *testing.T) {
	v := loadSharedVectors(t)
	if CredentialHeader != v.Contract.Header || DefaultIssuer != v.Contract.Issuer ||
		TTLMaxSeconds != v.Contract.TTLMaxSeconds || LeewaySeconds != v.Contract.LeewaySeconds ||
		MaxPoolNameLen != v.Contract.MaxPoolNameLength || DefaultMaxCacheAge != 15*time.Minute {
		t.Fatal("contract constants mismatch")
	}
	for _, tc := range v.AudienceCases {
		if got, err := CanonicalResolverAudience(tc.Endpoint); err != nil || got != tc.Expected {
			t.Fatalf("audience(%q) = (%q, %v), want %q", tc.Endpoint, got, err, tc.Expected)
		}
	}
	for _, bad := range v.InvalidAudienceCases {
		if _, err := CanonicalResolverAudience(bad); err == nil {
			t.Fatalf("audience(%q) expected error", bad)
		}
	}
	for _, k := range v.KidCases.Valid {
		if !IsValidKid(k) {
			t.Fatalf("expected valid kid %q", k)
		}
	}
	for _, k := range v.KidCases.Invalid {
		if IsValidKid(k) {
			t.Fatalf("expected invalid kid %q", k)
		}
	}

	for _, pv := range v.PositiveVectors {
		cfg := VerifierConfig{JWKSBase: "https://s/v1/credential-vault", ExpectedIssuer: pv.ExpectedIssuer, ExpectedAudience: pv.ExpectedAud, AllowedPools: pv.AllowedPools}
		sub, err := VerifyCredential(pv.Credential, v.Keys[pv.Kid], pv.DocumentSubject, cfg, time.Unix(pv.Now, 0))
		if err != nil || sub != pv.DocumentSubject {
			t.Fatalf("positive %q: got (%q, %v)", pv.Name, sub, err)
		}
	}
	for _, nv := range v.NegativeVectors {
		cfg := VerifierConfig{JWKSBase: "https://s/v1/credential-vault", ExpectedIssuer: nv.ExpectedIssuer, ExpectedAudience: nv.ExpectedAud, AllowedPools: nv.AllowedPools}
		jwk := nv.OverrideJWK
		if len(jwk) == 0 {
			jwk = v.Keys[nv.Kid]
		}
		_, err := VerifyCredential(nv.Credential, jwk, nv.DocumentSubject, cfg, time.Unix(nv.Now, 0))
		assertVerifyErrCode(t, nv.Name, err, nv.ExpectedError)

		if nv.Precheck {
			auth, err := NewCredentialVaultCallerAuth(ClientOptions{
				JWKSBase: cfg.JWKSBase, ExpectedIssuer: cfg.ExpectedIssuer, ExpectedAudience: cfg.ExpectedAudience, AllowedPools: cfg.AllowedPools,
				Transport: func(context.Context, string) (int, []byte, error) {
					t.Fatalf("precheck %q unexpectedly triggered HTTP fetch", nv.Name)
					return 0, nil, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = auth.VerifyCallerAt(context.Background(), nv.Credential, nv.DocumentSubject, time.Unix(nv.Now, 0))
			assertVerifyErrCode(t, "precheck/"+nv.Name, err, nv.ExpectedError)
			_ = auth.Close()
		}
	}
}

func TestJWKSClientLifecycleAndConcurrency(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	kid := "sbx.default.sbx-1.a1b2c3d4e5f6"
	aud, _ := CanonicalResolverAudience("https://resolver.internal:443/")
	nowSec := int64(1790000100)
	mode := "ok"

	auth, err := NewCredentialVaultCallerAuth(ClientOptions{
		JWKSBase:         "https://server.internal/v1/credential-vault",
		ExpectedAudience: aud,
		Now:              func() time.Time { return time.Unix(nowSec, 0) },
		Transport: func(_ context.Context, _ string) (int, []byte, error) {
			switch mode {
			case "ok":
				return http.StatusOK, []byte(`{"keys":[` + pubJWKJSON(t, key, kid) + `]}`), nil
			case "404":
				return http.StatusNotFound, []byte(`{}`), nil
			default:
				return http.StatusServiceUnavailable, []byte(`{}`), nil
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()

	// Fetch -> cached offline within 15m -> 503 after 15m fails closed without negative cache -> recovers -> 404 revokes & negative-caches.
	if sub, err := auth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1"); err != nil || sub != "sbx-1" || auth.JWKSFetchCount() != 1 {
		t.Fatalf("initial verify failed: sub=%q err=%v count=%d", sub, err, auth.JWKSFetchCount())
	}
	mode = "503"
	nowSec += 899
	if _, err := auth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1"); err != nil || auth.JWKSFetchCount() != 1 {
		t.Fatalf("offline cache hit failed: err=%v count=%d", err, auth.JWKSFetchCount())
	}
	nowSec += 2
	_, err = auth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1")
	assertVerifyErrCode(t, "503 refresh", err, ErrCodeUnknownKid)
	mode = "ok"
	if _, err := auth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1"); err != nil || auth.JWKSFetchCount() != 3 {
		t.Fatalf("503 recovery failed: err=%v count=%d", err, auth.JWKSFetchCount())
	}
	mode = "404"
	nowSec += 901
	_, err = auth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1")
	assertVerifyErrCode(t, "404 revoke", err, ErrCodeUnknownKid)
	_, err = auth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1")
	assertVerifyErrCode(t, "404 neg-cache", err, ErrCodeUnknownKid)
	if auth.JWKSFetchCount() != 4 {
		t.Fatalf("expected negative cache hit (count=4), got %d", auth.JWKSFetchCount())
	}

	// Singleflight + concurrency cap.
	var active, maxObserved atomic.Int32
	gate := make(chan struct{})
	concAuth, _ := NewCredentialVaultCallerAuth(ClientOptions{
		JWKSBase: "https://server.internal/v1/credential-vault", ExpectedAudience: aud, MaxConcurrentFetches: 2,
		Now: func() time.Time { return time.Unix(nowSec, 0) },
		Transport: func(_ context.Context, u string) (int, []byte, error) {
			cur := active.Add(1)
			for prev := maxObserved.Load(); cur > prev && !maxObserved.CompareAndSwap(prev, cur); prev = maxObserved.Load() {
			}
			<-gate
			active.Add(-1)
			k := u[strings.LastIndex(u, "/")+1:]
			return http.StatusOK, []byte(`{"keys":[` + pubJWKJSON(t, key, k) + `]}`), nil
		},
	})
	defer concAuth.Close()

	kids := []string{"pool.p1.v1", "pool.p1.v1", "pool.p1.v1", "pool.p2.v1", "pool.p3.v1"}
	var wg sync.WaitGroup
	for _, k := range kids {
		wg.Add(1)
		go func(kid string) {
			defer wg.Done()
			if _, err := concAuth.VerifyCaller(context.Background(), mintES512(t, key, kid, aud, nowSec), "sbx-1"); err != nil {
				t.Errorf("concurrent verify %s: %v", kid, err)
			}
		}(k)
	}
	time.Sleep(40 * time.Millisecond)
	close(gate)
	wg.Wait()
	if maxObserved.Load() > 2 || concAuth.JWKSFetchCount() != 3 {
		t.Fatalf("maxObserved=%d (want <=2), fetches=%d (want 3)", maxObserved.Load(), concAuth.JWKSFetchCount())
	}
}

func TestJWKSClientHTTPSPinningAndNoRedirects(t *testing.T) {
	if _, err := NewCredentialVaultCallerAuth(ClientOptions{JWKSBase: "http://s", ExpectedAudience: "credential-resolver@https://r"}); err == nil {
		t.Fatal("expected http:// jwks_base rejected")
	}
	key, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	kid, aud, nowSec := "pool.team.a.v1", "credential-resolver@https://resolver.internal", int64(1790000100)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/credential-vault/jwks/" + kid:
			_, _ = w.Write([]byte(`{"keys":[` + pubJWKJSON(t, key, kid) + `]}`))
		case "/v1/credential-vault/jwks/pool.redir.v1":
			http.Redirect(w, r, "/v1/credential-vault/jwks/"+kid, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tok := mintES512(t, key, kid, aud, nowSec)
	untrusted, _ := NewCredentialVaultCallerAuth(ClientOptions{JWKSBase: srv.URL + "/v1/credential-vault", ExpectedAudience: aud, Now: func() time.Time { return time.Unix(nowSec, 0) }})
	defer untrusted.Close()
	if _, err := untrusted.VerifyCaller(context.Background(), tok, "sbx-1"); err == nil {
		t.Fatal("expected untrusted TLS to fail")
	}

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	pinned, _ := NewCredentialVaultCallerAuth(ClientOptions{JWKSBase: srv.URL + "/v1/credential-vault", ExpectedAudience: aud, CACertPEM: caPEM, Now: func() time.Time { return time.Unix(nowSec, 0) }})
	defer pinned.Close()
	if sub, err := pinned.VerifyCaller(context.Background(), tok, "sbx-1"); err != nil || sub != "sbx-1" {
		t.Fatalf("pinned HTTPS failed: (%q, %v)", sub, err)
	}
	if _, err := pinned.VerifyCaller(context.Background(), mintES512(t, key, "pool.redir.v1", aud, nowSec), "sbx-1"); err == nil {
		t.Fatal("expected 302 redirect rejected")
	}
}

func TestParsePublicECP521JWKAndJWKSValidation(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-521 key: %v", err)
	}
	kid := "pool.p1.v1"
	validJWK := pubJWKJSON(t, key, kid)

	if _, err := parseJWKSResponse([]byte(`{"keys":[`+validJWK+`]}`), kid); err != nil {
		t.Fatalf("valid JWKS rejected: %v", err)
	}
	if _, err := parseJWKSResponse([]byte(`{"keys":[`+validJWK+`,`+validJWK+`]}`), kid); err == nil {
		t.Fatal("expected duplicate kid in JWKS to be rejected")
	}
	if _, err := parseJWKSResponse([]byte(`{"keys":[null]}`), kid); err == nil {
		t.Fatal("expected null entry in JWKS to be rejected")
	}

	zeros := base64.RawURLEncoding.EncodeToString(make([]byte, p521CoordBytes))
	shortCoord := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	cases := []struct {
		name string
		raw  string
	}{
		{"off_curve_zero", `{"kty":"EC","crv":"P-521","use":"sig","alg":"ES512","kid":"` + kid + `","x":"` + zeros + `","y":"` + zeros + `"}`},
		{"short_coords", `{"kty":"EC","crv":"P-521","use":"sig","alg":"ES512","kid":"` + kid + `","x":"` + shortCoord + `","y":"` + shortCoord + `"}`},
		{"padded_base64", `{"kty":"EC","crv":"P-521","use":"sig","alg":"ES512","kid":"` + kid + `","x":"` + zeros + `==","y":"` + zeros + `=="}`},
		{"private_d", `{"kty":"EC","crv":"P-521","use":"sig","alg":"ES512","kid":"` + kid + `","x":"` + zeros + `","y":"` + zeros + `","d":"AA"}`},
	}
	for _, tc := range cases {
		if _, _, err := parsePublicECP521JWK([]byte(tc.raw)); err == nil {
			t.Fatalf("%s: expected invalid JWK to be rejected", tc.name)
		}
		if _, err := parseJWKSResponse([]byte(`{"keys":[`+tc.raw+`]}`), kid); err == nil {
			t.Fatalf("%s: expected invalid JWKS entry to be rejected", tc.name)
		}
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewJWKSClient_ToleratesWrappedDefaultTransport(t *testing.T) {
	orig := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return orig.RoundTrip(r)
	})
	defer func() { http.DefaultTransport = orig }()

	client, err := NewJWKSClient(ClientOptions{
		JWKSBase:         "https://example.com/.well-known",
		ExpectedAudience: "https://resolver.example.com",
	})
	if err != nil {
		t.Fatalf("NewJWKSClient failed with wrapped http.DefaultTransport: %v", err)
	}
	_ = client.Close()
}
