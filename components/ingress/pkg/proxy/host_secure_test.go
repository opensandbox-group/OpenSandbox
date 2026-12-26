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

package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/signature"
	"github.com/stretchr/testify/assert"
)

// routeTestProvider stubs sandbox lookup for routing tests (non-empty access-token annotation).
type routeTestProvider struct{}

func (routeTestProvider) GetEndpoint(string) (*sandbox.EndpointInfo, error) {
	return &sandbox.EndpointInfo{
		Endpoint:          "127.0.0.1",
		SecureAccessToken: "annot-secret",
	}, nil
}

func (p routeTestProvider) ResolveEndpoint(_ context.Context, target sandbox.EndpointTarget) (*sandbox.EndpointInfo, error) {
	return p.GetEndpoint(target.SandboxID)
}

func (routeTestProvider) Start(context.Context) error { return nil }

func TestGetSandboxHostDefinition_HeaderSecureSig(t *testing.T) {
	secret := []byte("ingress-test-secret")
	sb := "gamma"
	port := 7777
	e := strconv.FormatUint(uint64(time.Now().Add(1*time.Hour).Unix()), 36)
	sig := signature.ExpectedHex8(signature.Inner(secret, signature.CanonicalBytes(sb, port, e))) + "k"

	p := &Proxy{
		mode:            ModeHeader,
		sandboxProvider: routeTestProvider{},
		secure:          &signature.Verifier{Keys: map[string][]byte{"k": secret}},
	}
	label := fmt.Sprintf("%s-%d-%s-%s", sb, port, e, sig)
	r := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	r.Host = label + ".gw.example.com"
	host, code, err := p.getSandboxHostDefinition(r)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, sb, host.ingressKey)
	assert.Equal(t, port, host.port)
}

func TestGetSandboxHostDefinition_HeaderSecureHeaderBypassSignedShape(t *testing.T) {
	sb := "gamma"
	port := 7777
	// 9 characters: 8-hex + 1 key id (header bypasses HMAC, but must match the signed-route format)
	sig := "aabbccdd" + "1"
	e := "0"
	label := fmt.Sprintf("%s-%d-%s-%s", sb, port, e, sig)

	p := &Proxy{mode: ModeHeader, sandboxProvider: routeTestProvider{}}
	r := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	r.Host = label + ".gw.example.com"
	r.Header.Set(signature.OpenSandboxSecureAccessCanonical, "annot-secret")
	host, code, err := p.getSandboxHostDefinition(r)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, sb, host.ingressKey)
	assert.Equal(t, port, host.port)
}

func TestGetSandboxHostDefinition_HeaderSecureHeaderBypassLegacy(t *testing.T) {
	p := &Proxy{mode: ModeHeader, sandboxProvider: routeTestProvider{}}
	r := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	r.Host = "mysb-9090.example.com"
	r.Header.Set(signature.OpenSandboxSecureAccessCanonical, "annot-secret")
	host, code, err := p.getSandboxHostDefinition(r)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "mysb", host.ingressKey)
	assert.Equal(t, 9090, host.port)
}

func TestGetSandboxHostDefinition_URISecureSig(t *testing.T) {
	secret := []byte("uri-mode-secret")
	sb := "d-e"
	port := 3000
	e := strconv.FormatUint(uint64(time.Now().Add(1*time.Hour).Unix()), 36)
	sig := signature.ExpectedHex8(signature.Inner(secret, signature.CanonicalBytes(sb, port, e))) + "a"

	p := &Proxy{
		mode:            ModeURI,
		sandboxProvider: routeTestProvider{},
		secure:          &signature.Verifier{Keys: map[string][]byte{"a": secret}},
	}
	path := fmt.Sprintf("/%s/%d/%s/%s/api/x", sb, port, e, sig)
	r := httptest.NewRequest(http.MethodGet, "http://ingress.local"+path, nil)
	host, code, err := p.getSandboxHostDefinition(r)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, sb, host.ingressKey)
	assert.Equal(t, port, host.port)
	assert.Equal(t, "/api/x", host.requestURI)
}

func TestGetSandboxHostDefinition_URISecureHeaderBypass(t *testing.T) {
	sb := "d-e"
	port := 3000
	e := "0"
	sig := "cafebabe" + "0"

	p := &Proxy{mode: ModeURI, sandboxProvider: routeTestProvider{}}
	path := fmt.Sprintf("/%s/%d/%s/%s/api/x", sb, port, e, sig)
	r := httptest.NewRequest(http.MethodGet, "http://ingress.local"+path, nil)
	r.Header.Set(signature.OpenSandboxSecureAccessCanonical, "annot-secret")
	host, code, err := p.getSandboxHostDefinition(r)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, sb, host.ingressKey)
	assert.Equal(t, port, host.port)
	assert.Equal(t, "/api/x", host.requestURI)
}

type statelessK8sTestProvider struct {
	info *sandbox.EndpointInfo
}

func (p statelessK8sTestProvider) ResolveEndpoint(_ context.Context, _ sandbox.EndpointTarget) (*sandbox.EndpointInfo, error) {
	cp := *p.info
	return &cp, nil
}

func (statelessK8sTestProvider) Start(context.Context) error { return nil }

func TestGetSandboxHostDefinition_StatelessKubernetesSecureAccess(t *testing.T) {
	secretA := []byte("cross-lang-k8s-secret")
	secretB := []byte("rotated-k8s-secret")
	const expectedVector = "6I-872xcL0eg4MB5lcXuHRwyOWrBt_-W"

	// Uses normalized CR name "sandbox-12345" while external route carries "12345"
	// (AgentSandbox case) and verifies exact cross-language vector parity.
	provider := statelessK8sTestProvider{
		info: &sandbox.EndpointInfo{
			Endpoint:             "10.0.0.42",
			SecureAccessRequired: true,
			SecureAccessKeyID:    "a",
			SandboxNamespace:     "tenant-a",
			SandboxName:          "sandbox-12345",
			SandboxUID:           "550e8400-e29b-41d4-a716-446655440000",
		},
	}

	pHeader := &Proxy{
		mode:            ModeHeader,
		sandboxProvider: provider,
		secure:          &signature.Verifier{Keys: map[string][]byte{"a": secretA}},
	}

	// Valid derived static header succeeds (Header mode).
	r := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	r.Host = "12345-8080.gw.example.com"
	r.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedVector)
	host, code, err := pHeader.getSandboxHostDefinition(r)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "12345", host.ingressKey)
	assert.Equal(t, 8080, host.port)

	// Valid derived static header succeeds (URI mode).
	pURI := &Proxy{
		mode:            ModeURI,
		sandboxProvider: provider,
		secure:          &signature.Verifier{Keys: map[string][]byte{"a": secretA}},
	}
	rURI := httptest.NewRequest(http.MethodGet, "http://ingress.local/12345/8080/ping", nil)
	rURI.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedVector)
	host, code, err = pURI.getSandboxHostDefinition(rURI)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "/ping", host.requestURI)

	// Wrong static header fails with 401 even on a valid signed route.
	exp := strconv.FormatUint(uint64(time.Now().Add(1*time.Hour).Unix()), 36)
	validSigA := signature.ExpectedHex8(signature.Inner(secretA, signature.CanonicalBytes("12345", 8080, exp))) + "a"
	rWrong := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	rWrong.Host = fmt.Sprintf("12345-8080-%s-%s.gw.example.com", exp, validSigA)
	rWrong.Header.Set(signature.OpenSandboxSecureAccessCanonical, "wrong-token")
	_, code, err = pHeader.getSandboxHostDefinition(rWrong)
	assert.ErrorIs(t, err, signature.ErrSecureHeaderMismatch)
	assert.Equal(t, http.StatusUnauthorized, code)

	// Missing static header on unsigned route fails with 401.
	rMissing := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	rMissing.Host = "12345-8080.gw.example.com"
	_, code, err = pHeader.getSandboxHostDefinition(rMissing)
	assert.ErrorIs(t, err, signature.ErrSignatureRequired)
	assert.Equal(t, http.StatusUnauthorized, code)

	// Key rotation: retired key "a" removed, only new key "b" remains.
	pRotated := &Proxy{
		mode:            ModeHeader,
		sandboxProvider: provider,
		secure:          &signature.Verifier{Keys: map[string][]byte{"b": secretB}},
	}
	// Static header pinned to retired key "a" fails closed with 503.
	rRetiredStatic := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	rRetiredStatic.Host = "12345-8080.gw.example.com"
	rRetiredStatic.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedVector)
	_, code, err = pRotated.getSandboxHostDefinition(rRetiredStatic)
	assert.ErrorIs(t, err, signature.ErrVerifierNotConfigured)
	assert.Equal(t, http.StatusServiceUnavailable, code)

	// Newly minted signed URL under active key "b" (without static header) still succeeds.
	validSigB := signature.ExpectedHex8(signature.Inner(secretB, signature.CanonicalBytes("12345", 8080, exp))) + "b"
	rNewSigned := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	rNewSigned.Host = fmt.Sprintf("12345-8080-%s-%s.gw.example.com", exp, validSigB)
	host, code, err = pRotated.getSandboxHostDefinition(rNewSigned)
	assert.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "12345", host.ingressKey)

	// Missing verifier altogether fails closed with 503.
	pNoVerifier := &Proxy{
		mode:            ModeHeader,
		sandboxProvider: provider,
	}
	rNoVerifier := httptest.NewRequest(http.MethodGet, "http://example/", nil)
	rNoVerifier.Host = "12345-8080.gw.example.com"
	rNoVerifier.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedVector)
	_, code, err = pNoVerifier.getSandboxHostDefinition(rNoVerifier)
	assert.ErrorIs(t, err, signature.ErrVerifierNotConfigured)
	assert.Equal(t, http.StatusServiceUnavailable, code)
}
