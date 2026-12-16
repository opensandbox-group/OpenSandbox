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

//go:build ignore

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

const (
	coordBytes = 66
	sigBytes   = 132
)

type vectorFile struct {
	Contract             map[string]any     `json:"contract"`
	AudienceCases        []audienceCase     `json:"audience_cases"`
	InvalidAudienceCases []string           `json:"invalid_audience_cases"`
	KidCases             kidCases           `json:"kid_cases"`
	Keys                 map[string]jwkItem `json:"keys"`
	PositiveVectors      []positiveVector   `json:"positive_vectors"`
	NegativeVectors      []negativeVector   `json:"negative_vectors"`
}

type kidCases struct {
	Valid   []string `json:"valid"`
	Invalid []string `json:"invalid"`
}

type audienceCase struct {
	Endpoint string `json:"endpoint"`
	Expected string `json:"expected"`
}

type jwkItem struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

type positiveVector struct {
	Name            string   `json:"name"`
	Credential      string   `json:"credential"`
	Kid             string   `json:"kid"`
	DocumentSubject string   `json:"document_subject"`
	ExpectedIssuer  string   `json:"expected_issuer"`
	ExpectedAud     string   `json:"expected_aud"`
	AllowedPools    []string `json:"allowed_pools,omitempty"`
	Now             int64    `json:"now"`
}

type negativeVector struct {
	Name            string         `json:"name"`
	Credential      string         `json:"credential"`
	Kid             string         `json:"kid,omitempty"`
	OverrideJWK     map[string]any `json:"override_jwk,omitempty"`
	DocumentSubject string         `json:"document_subject"`
	ExpectedIssuer  string         `json:"expected_issuer"`
	ExpectedAud     string         `json:"expected_aud"`
	AllowedPools    []string       `json:"allowed_pools,omitempty"`
	Now             int64          `json:"now"`
	ExpectedError   string         `json:"expected_error"`
	Precheck        bool           `json:"precheck,omitempty"`
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func mustJSON(v any) []byte {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return out
}

func makeJWK(pub *ecdsa.PublicKey, kid string) jwkItem {
	jwk := jose.JSONWebKey{
		Key:       pub,
		KeyID:     kid,
		Algorithm: string(jose.ES512),
		Use:       "sig",
	}
	raw, err := jwk.Public().MarshalJSON()
	if err != nil {
		panic(err)
	}
	var item jwkItem
	if err := json.Unmarshal(raw, &item); err != nil {
		panic(err)
	}
	return item
}

func signES512(key *ecdsa.PrivateKey, header, claims map[string]any) string {
	tok := jwt.NewWithClaims(jwt.SigningMethodES512, jwt.MapClaims(claims))
	tok.Header = header
	signed, err := tok.SignedString(key)
	if err != nil {
		panic(err)
	}
	return signed
}

func signES512DER(key *ecdsa.PrivateKey, header, claims map[string]any) string {
	// Intentionally malformed DER signature to test rejection of non-P1363 signatures.
	signingInput := b64(mustJSON(header)) + "." + b64(mustJSON(claims))
	digest := sha512.Sum512([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		panic(err)
	}
	der, err := asn1.Marshal(struct{ R, S *big.Int }{r, s})
	if err != nil {
		panic(err)
	}
	return signingInput + "." + b64(der)
}

func signHS256(secret []byte, header, claims map[string]any) string {
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims(claims))
	tok.Header = header
	signed, err := tok.SignedString(secret)
	if err != nil {
		panic(err)
	}
	return signed
}

func main() {
	sidecarKey, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		panic(err)
	}
	poolKey, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		panic(err)
	}
	dottedPoolKey, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		panic(err)
	}

	const (
		sbxID         = "550e8400-e29b-41d4-a716-446655440000"
		sidecarKid    = "sbx.default.550e8400-e29b-41d4-a716-446655440000.a1b2c3d4e5f6"
		poolKid       = "pool.pool-a.v2"
		dottedPoolKid = "pool.team.a.v1"
		issuer        = "opensandbox"
		aud           = "credential-resolver@https://resolver.internal"
		iat           = int64(1790000000)
		exp           = int64(1790000900)
		jti           = "kX9sT2vZ8qLm4NpR6wYb3A"
	)

	baseClaims := func(sub string) map[string]any {
		return map[string]any{
			"iss": issuer,
			"aud": aud,
			"sub": sub,
			"iat": iat,
			"exp": exp,
			"jti": jti,
		}
	}

	claimsWithExtra := baseClaims(sbxID)
	claimsWithExtra["extra_future_claim"] = "ignored"

	out := vectorFile{
		Contract: map[string]any{
			"header":               "OpenSandbox-Egress-Credential",
			"alg":                  "ES512",
			"crv":                  "P-521",
			"kty":                  "EC",
			"issuer":               issuer,
			"ttl_max_seconds":      900,
			"leeway_seconds":       30,
			"signature_bytes":      sigBytes,
			"sidecar_kid_pattern":  `^sbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})$`,
			"pool_kid_pattern":     `^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$`,
			"max_pool_name_length": 253,
		},
		AudienceCases: []audienceCase{
			{Endpoint: "https://resolver.internal", Expected: "credential-resolver@https://resolver.internal"},
			{Endpoint: "https://resolver.internal:443/", Expected: "credential-resolver@https://resolver.internal"},
			{Endpoint: "https://resolver.internal:0443/egress/", Expected: "credential-resolver@https://resolver.internal/egress"},
			{Endpoint: "https://Resolver.Internal:443/egress/", Expected: "credential-resolver@https://resolver.internal/egress"},
			{Endpoint: "https://resolver.internal:8443/egress", Expected: "credential-resolver@https://resolver.internal:8443/egress"},
			{Endpoint: "https://resolver.internal:08443/egress", Expected: "credential-resolver@https://resolver.internal:8443/egress"},
			{Endpoint: "https://resolver.internal/café/v1/", Expected: "credential-resolver@https://resolver.internal/caf%C3%A9/v1"},
			{Endpoint: "http://127.0.0.1:9000", Expected: "credential-resolver@http://127.0.0.1:9000"},
			{Endpoint: "http://localhost:80/", Expected: "credential-resolver@http://localhost"},
			{Endpoint: "http://localhost:0080/", Expected: "credential-resolver@http://localhost"},
			{Endpoint: "http://[::1]:80/api", Expected: "credential-resolver@http://[::1]/api"},
			{Endpoint: "https://[0:0:0:0:0:0:0:1]/vault", Expected: "credential-resolver@https://[0:0:0:0:0:0:0:1]/vault"},
		},
		InvalidAudienceCases: []string{
			"http://resolver.internal",
			"unix:///run/spi.sock",
			"https://user:pass@resolver.internal",
			"https://resolver.internal?foo=1",
			"https://resolver.internal#frag",
			"https://resolver.internal?",
		},
		KidCases: kidCases{
			Valid: []string{
				"pool.team.a.v1",
				"sbx.default.sbx-1.a1b2c3d4e5f6",
				"pool." + strings.Repeat("a", 253) + ".v1",
			},
			Invalid: []string{
				"pool." + strings.Repeat("a", 254) + ".v1",
				"pool-a:v1",
				"pool.team..a.v1",
				"pool..a.v1",
				"sbx.default.sbx-1.short",
				"pool.a.v0",
				"pool.pool-a.v1\n",
				"sbx.default.sbx-1.a1b2c3d4e5f6\n",
				"pool." + strings.Repeat("a.", 1500) + "a.v1",
			},
		},
		Keys: map[string]jwkItem{
			sidecarKid:    makeJWK(&sidecarKey.PublicKey, sidecarKid),
			poolKid:       makeJWK(&poolKey.PublicKey, poolKid),
			dottedPoolKid: makeJWK(&dottedPoolKey.PublicKey, dottedPoolKid),
		},
		PositiveVectors: []positiveVector{
			{
				Name:            "sidecar_valid",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": sidecarKid}, baseClaims(sbxID)),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 60,
			},
			{
				Name:            "pool_valid",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				AllowedPools:    []string{"pool-a"},
				Now:             iat + 60,
			},
			{
				Name:            "dotted_pool_valid",
				Credential:      signES512(dottedPoolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": dottedPoolKid}, baseClaims(sbxID)),
				Kid:             dottedPoolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				AllowedPools:    []string{"team.a"},
				Now:             iat + 60,
			},
			{
				Name:            "leeway_exp_boundary",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": sidecarKid}, baseClaims(sbxID)),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             exp + 30,
			},
			{
				Name:            "unknown_payload_claims_ignored",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "kid": sidecarKid}, claimsWithExtra),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
			},
		},
		NegativeVectors: []negativeVector{
			{
				Name:            "alg_none",
				Credential:      b64(mustJSON(map[string]any{"alg": "none", "typ": "JWT", "kid": poolKid})) + "." + b64(mustJSON(baseClaims(sbxID))) + ".sig",
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "alg_pinned",
				Precheck:        true,
			},
			{
				Name:            "alg_hs256",
				Credential:      signHS256([]byte("secret"), map[string]any{"alg": "HS256", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "alg_pinned",
				Precheck:        true,
			},
			{
				Name:            "alg_eddsa",
				Credential:      b64(mustJSON(map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": poolKid})) + "." + b64(mustJSON(baseClaims(sbxID))) + ".sig",
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "alg_pinned",
				Precheck:        true,
			},
			{
				Name:            "asn1_der_signature_rejected",
				Credential:      signES512DER(sidecarKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": sidecarKid}, baseClaims(sbxID)),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "signature",
			},
			{
				Name:            "bad_typ",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "typ": "at+jwt", "kid": sidecarKid}, baseClaims(sbxID)),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "typ_invalid",
				Precheck:        true,
			},
			{
				Name:            "unknown_header_jku",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": sidecarKid, "jku": "https://evil.example/jwks"}, baseClaims(sbxID)),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "header_parameter",
				Precheck:        true,
			},
			{
				Name:            "kid_colon_rejected",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": "pool-a:v2"}, baseClaims(sbxID)),
				Kid:             "pool-a:v2",
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "kid_grammar",
				Precheck:        true,
			},
			{
				Name:            "sidecar_impersonates_other_sandbox",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": sidecarKid}, baseClaims("other-sandbox-id")),
				Kid:             sidecarKid,
				DocumentSubject: "other-sandbox-id",
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "kid_scope_mismatch",
				Precheck:        true,
			},
			{
				Name:            "sub_body_mismatch",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				DocumentSubject: "different-sandbox",
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "subject_mismatch",
			},
			{
				Name:            "pool_not_allowed",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				AllowedPools:    []string{"pool-b"},
				Now:             iat + 10,
				ExpectedError:   "pool_not_allowed",
				Precheck:        true,
			},
			{
				Name:            "wrong_aud",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     "credential-resolver@https://resolver.internal/other-prefix",
				Now:             iat + 10,
				ExpectedError:   "audience",
			},
			{
				Name: "array_aud_rejected",
				Credential: signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, map[string]any{
					"iss": issuer, "aud": []string{aud}, "sub": sbxID, "iat": iat, "exp": exp, "jti": jti,
				}),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "audience",
			},
			{
				Name: "missing_jti_rejected",
				Credential: signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, map[string]any{
					"iss": issuer, "aud": aud, "sub": sbxID, "iat": iat, "exp": exp,
				}),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "jti_missing",
			},
			{
				Name: "float_exp_rejected",
				Credential: signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, map[string]any{
					"iss": issuer, "aud": aud, "sub": sbxID, "iat": iat, "exp": float64(exp) + 0.5, "jti": jti,
				}),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "window",
			},
			{
				Name:            "expired_past_leeway",
				Credential:      signES512(sidecarKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": sidecarKid}, baseClaims(sbxID)),
				Kid:             sidecarKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             exp + 31,
				ExpectedError:   "expired",
			},
			{
				Name: "ttl_exceeds_900s",
				Credential: signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, map[string]any{
					"iss": issuer, "aud": aud, "sub": sbxID, "iat": iat, "exp": iat + 901, "jti": jti,
				}),
				Kid:             poolKid,
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "window",
			},
			{
				Name:            "jwk_alg_mismatch",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				OverrideJWK:     map[string]any{"kty": "EC", "crv": "P-521", "x": makeJWK(&poolKey.PublicKey, poolKid).X, "y": makeJWK(&poolKey.PublicKey, poolKid).Y, "kid": poolKid, "alg": "ES256", "use": "sig"},
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "unknown_kid",
			},
			{
				Name:            "jwk_private_d_rejected",
				Credential:      signES512(poolKey, map[string]any{"alg": "ES512", "typ": "JWT", "kid": poolKid}, baseClaims(sbxID)),
				Kid:             poolKid,
				OverrideJWK:     map[string]any{"kty": "EC", "crv": "P-521", "x": makeJWK(&poolKey.PublicKey, poolKid).X, "y": makeJWK(&poolKey.PublicKey, poolKid).Y, "d": "AA", "kid": poolKid, "alg": "ES512", "use": "sig"},
				DocumentSubject: sbxID,
				ExpectedIssuer:  issuer,
				ExpectedAud:     aud,
				Now:             iat + 10,
				ExpectedError:   "unknown_kid",
			},
		},
	}

	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		panic(err)
	}
	target := filepath.Join("testdata", "resolver_auth_vectors.json")
	if err := os.WriteFile(target, append(raw, '\n'), 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("wrote %s (%d bytes)\n", target, len(raw)+1)
}
