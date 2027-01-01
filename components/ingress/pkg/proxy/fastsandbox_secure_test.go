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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/routescope"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/signature"
	"github.com/alibaba/opensandbox/ingress/pkg/wake"
)

func mintTestF1(secret []byte, keyID, namespace, sandboxID string, port int) string {
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(fmt.Sprintf("opensandbox-fsb-route-v1\n%s\n%s\n%d\n", namespace, sandboxID, port)))
	mac := base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
	ns := base64.RawURLEncoding.EncodeToString([]byte(namespace))
	sb := base64.RawURLEncoding.EncodeToString([]byte(sandboxID))
	return fmt.Sprintf("f1.%s.%s.%d.%s.%s", ns, sb, port, keyID, mac)
}

func mintTestF2(secret []byte, keyID, namespace, sandboxID string, port int, expiresSec uint64) string {
	expiresB36 := strconv.FormatUint(expiresSec, 36)
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(fmt.Sprintf("opensandbox-fsb-route-v2\n%s\n%s\n%d\n%s\n", namespace, sandboxID, port, expiresB36)))
	mac := base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
	ns := base64.RawURLEncoding.EncodeToString([]byte(namespace))
	sb := base64.RawURLEncoding.EncodeToString([]byte(sandboxID))
	return fmt.Sprintf("f2.%s.%s.%d.%s.%s.%s", ns, sb, port, expiresB36, keyID, mac)
}

func mintTestWildcardSignedHost(secret []byte, keyID, sandboxID string, port int, expiresSec uint64) string {
	expiresB36 := strconv.FormatUint(expiresSec, 36)
	canonical := signature.CanonicalBytes(sandboxID, port, expiresB36)
	sig := signature.ExpectedHex8(signature.Inner(secret, canonical)) + keyID
	return fmt.Sprintf("%s-%d-%s-%s.sandbox.example.com", sandboxID, port, expiresB36, sig)
}

type fakeSecureFastPath struct {
	upstreamURL string
	sandboxUID  string
	annotations map[string]string
	paused      atomic.Bool
	resumeCalls atomic.Int32
}

func (f *fakeSecureFastPath) ResolveEndpoint(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
	if f.paused.Load() {
		return nil, status.Error(codes.Unavailable, "assignment is not ready")
	}
	return &fastpathv2.ResolveEndpointResponse{
		SandboxUid:           f.sandboxUID,
		ProxyEndpoint:        f.upstreamURL + "/v1/sandboxes/" + f.sandboxUID + "/ports/8080",
		RequiredHeaders:      map[string]string{sandbox.FastSandboxCredential: "route-cred"},
		ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
		Annotations:          f.annotations,
	}, nil
}

func (f *fakeSecureFastPath) GetSandbox(_ context.Context, req *fastpathv2.GetSandboxRequest, _ ...grpc.CallOption) (*fastpathv2.GetSandboxResponse, error) {
	ns := req.GetSandbox().GetNamespacedName().GetNamespace()
	name := req.GetSandbox().GetNamespacedName().GetName()
	if f.paused.Load() {
		return &fastpathv2.GetSandboxResponse{
			Sandbox: &fastpathv2.SandboxInfo{
				Identity:    &fastpathv2.SandboxIdentity{Uid: f.sandboxUID, Namespace: ns, Name: name},
				Runtime:     &fastpathv2.RuntimeInfo{State: fastpathv2.RuntimeState_RUNTIME_STATE_PAUSED},
				DataPlane:   &fastpathv2.DataPlaneInfo{State: fastpathv2.DataPlaneState_DATA_PLANE_STATE_UNAVAILABLE},
				State:       fastpathv2.SandboxState_SANDBOX_STATE_PAUSED,
				Checkpoint:  &fastpathv2.CheckpointInfo{CheckpointId: "ckpt-1"},
				Annotations: f.annotations,
			},
		}, nil
	}
	return &fastpathv2.GetSandboxResponse{
		Sandbox: &fastpathv2.SandboxInfo{
			Identity:    &fastpathv2.SandboxIdentity{Uid: f.sandboxUID, Namespace: ns, Name: name},
			Runtime:     &fastpathv2.RuntimeInfo{State: fastpathv2.RuntimeState_RUNTIME_STATE_READY},
			DataPlane:   &fastpathv2.DataPlaneInfo{State: fastpathv2.DataPlaneState_DATA_PLANE_STATE_READY},
			State:       fastpathv2.SandboxState_SANDBOX_STATE_RUNNING,
			Ready:       true,
			Annotations: f.annotations,
		},
	}, nil
}

func (f *fakeSecureFastPath) ResumeSandbox(_ context.Context, req *fastpathv2.ResumeSandboxRequest, _ ...grpc.CallOption) (*fastpathv2.ResumeSandboxResponse, error) {
	f.resumeCalls.Add(1)
	f.paused.Store(false)
	ns := req.GetSandbox().GetNamespacedName().GetNamespace()
	name := req.GetSandbox().GetNamespacedName().GetName()
	return &fastpathv2.ResumeSandboxResponse{
		Sandbox: &fastpathv2.SandboxInfo{
			Identity:    &fastpathv2.SandboxIdentity{Uid: f.sandboxUID, Namespace: ns, Name: name},
			Runtime:     &fastpathv2.RuntimeInfo{State: fastpathv2.RuntimeState_RUNTIME_STATE_READY},
			DataPlane:   &fastpathv2.DataPlaneInfo{State: fastpathv2.DataPlaneState_DATA_PLANE_STATE_READY},
			State:       fastpathv2.SandboxState_SANDBOX_STATE_RUNNING,
			Ready:       true,
			Annotations: f.annotations,
		},
	}, nil
}

type countingPolicy struct {
	calls atomic.Int32
}

func (c *countingPolicy) WakeAllowed(context.Context, string, string) bool {
	c.calls.Add(1)
	return true
}

func TestFastSandboxSecureAccessHeaderAndURIMatrix(t *testing.T) {
	var seenSecureHeader atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenSecureHeader.Store(r.Header.Get(signature.OpenSandboxSecureAccessCanonical))
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	secretA := []byte("secret-key-a-32-bytes-0123456789")
	secretB := []byte("secret-key-b-32-bytes-0123456789")
	keys := map[string][]byte{"a": secretA, "b": secretB}
	sigVerifier := &signature.Verifier{Keys: keys}
	scopeVerifier := &routescope.Verifier{Keys: keys}

	fp := &fakeSecureFastPath{
		upstreamURL: upstream.URL,
		sandboxUID:  "uid-fsb-1",
		annotations: map[string]string{sandbox.AnnotationSecureAccess: "v1:a"},
	}
	provider := sandbox.NewFastSandboxProviderWithResolver(fp, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	p := NewProxy(provider, ModeHeader, nil, sigVerifier, scopeVerifier, WithFastSandboxNamespace("tenant-a"))

	expectedStatic, err := sigVerifier.DeriveFastSandboxStaticToken("a", "tenant-a", "fsb-123", "uid-fsb-1")
	require.NoError(t, err)
	f1Token := mintTestF1(secretA, "a", "tenant-a", "fsb-123", 8080)
	f2Valid := mintTestF2(secretA, "a", "tenant-a", "fsb-123", 8080, uint64(time.Now().Add(time.Hour).Unix()))
	f2Expired := mintTestF2(secretA, "a", "tenant-a", "fsb-123", 8080, uint64(time.Now().Add(-time.Minute).Unix()))

	// 1. f1 without static header -> 401
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f1Token)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// 2. f1 with wrong static header -> 401
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f1Token)
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, "wrong-token")
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// 3. f1 with matching static header -> 200 and header stripped before upstream
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f1Token)
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedStatic)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "", seenSecureHeader.Load())

	// 4. f2 valid without header -> 200
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f2Valid)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// 5. f2 valid + wrong static header -> 401 fail-fast (no fallback to f2)
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f2Valid)
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, "stale-header")
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// 6. f2 expired -> 401
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f2Expired)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// 7. Wildcard signed Host without header -> 200
	signedHost := mintTestWildcardSignedHost(secretA, "a", "fsb-123", 8080, uint64(time.Now().Add(time.Hour).Unix()))
	req = httptest.NewRequest(http.MethodGet, "http://"+signedHost+"/ping", nil)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// 8. Wildcard signed Host + wrong header -> 401 fail-fast
	req = httptest.NewRequest(http.MethodGet, "http://"+signedHost+"/ping", nil)
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, "bad")
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// 9. Wildcard unsigned Host without header -> 401; with valid static header -> 200
	req = httptest.NewRequest(http.MethodGet, "http://fsb-123-8080.sandbox.example.com/ping", nil)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	req = httptest.NewRequest(http.MethodGet, "http://fsb-123-8080.sandbox.example.com/ping", nil)
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedStatic)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// 10. URI mode with f2 valid -> 200
	pURI := NewProxy(provider, ModeURI, nil, sigVerifier, scopeVerifier)
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/"+f2Valid+"/ping", nil)
	rec = httptest.NewRecorder()
	pURI.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// 11. Key rotation: after key "a" is retired, f2 signed with active key "b" still passes without static header
	rotatedKeys := map[string][]byte{"b": secretB}
	pRotated := NewProxy(provider, ModeHeader, nil, &signature.Verifier{Keys: rotatedKeys}, &routescope.Verifier{Keys: rotatedKeys})
	f2Rotated := mintTestF2(secretB, "b", "tenant-a", "fsb-123", 8080, uint64(time.Now().Add(time.Hour).Unix()))
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f2Rotated)
	rec = httptest.NewRecorder()
	pRotated.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// Static header check against retired key "a" fails closed with 503
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, mintTestF1(secretB, "b", "tenant-a", "fsb-123", 8080))
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedStatic)
	rec = httptest.NewRecorder()
	pRotated.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestFastSandboxStaticTokenCrossLanguageVector(t *testing.T) {
	verifier := &signature.Verifier{Keys: map[string][]byte{"k": []byte("shared-secret")}}
	token, err := verifier.DeriveFastSandboxStaticToken("k", "tenant-a", "fsb-123", "uid-fsb-123")
	require.NoError(t, err)
	require.Equal(t, "JN9oY5RMZ2rCn5Gh_K7ol-29JG1-crKS", token)
}

func TestFastSandboxSecureAccessBlocksPreAuthWake(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	secret := []byte("secret-key-a-32-bytes-0123456789")
	keys := map[string][]byte{"a": secret}
	sigVerifier := &signature.Verifier{Keys: keys}
	scopeVerifier := &routescope.Verifier{Keys: keys}

	fp := &fakeSecureFastPath{
		upstreamURL: upstream.URL,
		sandboxUID:  "uid-fsb-paused",
		annotations: map[string]string{sandbox.AnnotationSecureAccess: "v1:a"},
	}
	fp.paused.Store(true)

	provider := sandbox.NewFastSandboxProviderWithResolver(fp, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	pol := &countingPolicy{}
	waker, err := wake.NewWaker(wake.Config{ParkBudget: time.Second, ParkMax: 8, RestoreMax: 4}, provider, nil, pol)
	require.NoError(t, err)

	p := NewProxy(provider, ModeHeader, nil, sigVerifier, scopeVerifier, WithWaker(waker), WithFastSandboxNamespace("tenant-a"))

	// Unauthenticated f1 request to paused secure sandbox must return 401 without calling ResumeSandbox or WakeAllowed.
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, mintTestF1(secret, "a", "tenant-a", "fsb-paused", 8080))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, int32(0), fp.resumeCalls.Load())
	require.Equal(t, int32(0), pol.calls.Load())

	// Wrong header on wildcard host must also return 401 without waking.
	req = httptest.NewRequest(http.MethodGet, "http://fsb-paused-8080.sandbox.example.com/ping", nil)
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, "wrong")
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, int32(0), fp.resumeCalls.Load())

	// Authenticated request wakes the sandbox and succeeds.
	expectedStatic, err := sigVerifier.DeriveFastSandboxStaticToken("a", "tenant-a", "fsb-paused", "uid-fsb-paused")
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, mintTestF1(secret, "a", "tenant-a", "fsb-paused", 8080))
	req.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedStatic)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int32(1), fp.resumeCalls.Load())
	require.Equal(t, int32(1), pol.calls.Load())
}

func TestFastSandboxMalformedAnnotationFailsClosedBeforeWake(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	secret := []byte("secret-key-a-32-bytes-0123456789")
	keys := map[string][]byte{"a": secret}
	sigVerifier := &signature.Verifier{Keys: keys}
	scopeVerifier := &routescope.Verifier{Keys: keys}

	fp := &fakeSecureFastPath{
		upstreamURL: upstream.URL,
		sandboxUID:  "uid-fsb-bad-ann",
		annotations: map[string]string{sandbox.AnnotationSecureAccess: "v2:k1"},
	}
	fp.paused.Store(true)

	provider := sandbox.NewFastSandboxProviderWithResolver(fp, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	pol := &countingPolicy{}
	waker, err := wake.NewWaker(wake.Config{ParkBudget: time.Second, ParkMax: 8, RestoreMax: 4}, provider, nil, pol)
	require.NoError(t, err)

	p := NewProxy(provider, ModeHeader, nil, sigVerifier, scopeVerifier, WithWaker(waker), WithFastSandboxNamespace("tenant-a"))

	// Even with a valid f2 signed scope, a malformed/unknown annotation version must fail closed (503) before waking.
	f2Valid := mintTestF2(secret, "a", "tenant-a", "fsb-bad-ann", 8080, uint64(time.Now().Add(time.Hour).Unix()))
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	req.Header.Set(SandboxIngress, f2Valid)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, int32(0), fp.resumeCalls.Load())
	require.Equal(t, int32(0), pol.calls.Load())
}

type convergingFastPath struct {
	*fakeSecureFastPath
	converging atomic.Bool
	probeReady chan struct{}
}

func (c *convergingFastPath) ResolveEndpoint(ctx context.Context, req *fastpathv2.ResolveEndpointRequest, opts ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
	if c.converging.Load() {
		return nil, status.Error(codes.Unavailable, "assignment is not ready")
	}
	return c.fakeSecureFastPath.ResolveEndpoint(ctx, req, opts...)
}

func (c *convergingFastPath) GetSandbox(ctx context.Context, req *fastpathv2.GetSandboxRequest, opts ...grpc.CallOption) (*fastpathv2.GetSandboxResponse, error) {
	ns := req.GetSandbox().GetNamespacedName().GetNamespace()
	name := req.GetSandbox().GetNamespacedName().GetName()
	if c.converging.Load() {
		select {
		case c.probeReady <- struct{}{}:
		default:
		}
		return &fastpathv2.GetSandboxResponse{
			Sandbox: &fastpathv2.SandboxInfo{
				Identity:    &fastpathv2.SandboxIdentity{Uid: c.sandboxUID, Namespace: ns, Name: name},
				Runtime:     &fastpathv2.RuntimeInfo{State: fastpathv2.RuntimeState_RUNTIME_STATE_CREATING},
				DataPlane:   &fastpathv2.DataPlaneInfo{State: fastpathv2.DataPlaneState_DATA_PLANE_STATE_PENDING},
				State:       fastpathv2.SandboxState_SANDBOX_STATE_RUNNING,
				Annotations: c.annotations,
			},
		}, nil
	}
	return c.fakeSecureFastPath.GetSandbox(ctx, req, opts...)
}

func TestFastSandboxConvergingRejectsUnauthBeforeParkingSlot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	secret := []byte("secret-key-a-32-bytes-0123456789")
	keys := map[string][]byte{"a": secret}
	sigVerifier := &signature.Verifier{Keys: keys}
	scopeVerifier := &routescope.Verifier{Keys: keys}

	baseFP := &fakeSecureFastPath{
		upstreamURL: upstream.URL,
		sandboxUID:  "uid-fsb-conv",
		annotations: map[string]string{sandbox.AnnotationSecureAccess: "v1:a"},
	}
	fp := &convergingFastPath{
		fakeSecureFastPath: baseFP,
		probeReady:         make(chan struct{}, 1),
	}
	fp.converging.Store(true)

	provider := sandbox.NewFastSandboxProviderWithResolver(fp, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	// ParkMax=1: the single authorized converging starter holds the only slot.
	waker, err := wake.NewWaker(wake.Config{ParkBudget: 2 * time.Second, ParkMax: 1, RestoreMax: 1, RetryInterval: 20 * time.Millisecond}, provider, nil, wake.AllowAll())
	require.NoError(t, err)

	p := NewProxy(provider, ModeHeader, nil, sigVerifier, scopeVerifier, WithWaker(waker), WithFastSandboxNamespace("tenant-a"))
	expectedStatic, err := sigVerifier.DeriveFastSandboxStaticToken("a", "tenant-a", "fsb-conv", "uid-fsb-conv")
	require.NoError(t, err)
	f1Token := mintTestF1(secret, "a", "tenant-a", "fsb-conv", 8080)

	// Start an authorized request that enters Converging and holds the sole parkingLot slot.
	authDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
		req.Header.Set(SandboxIngress, f1Token)
		req.Header.Set(signature.OpenSandboxSecureAccessCanonical, expectedStatic)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		authDone <- rec.Code
	}()

	<-fp.probeReady
	// Wait briefly until the starter parks in waitConverging.
	time.Sleep(30 * time.Millisecond)

	// Unauthenticated request joining the converging flight must immediately get 401 (not 503 parking-lot-full and not wait).
	unauthReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/ping", nil)
	unauthReq.Header.Set(SandboxIngress, f1Token)
	unauthRec := httptest.NewRecorder()
	p.ServeHTTP(unauthRec, unauthReq)
	require.Equal(t, http.StatusUnauthorized, unauthRec.Code)

	// Unblock convergence so the authorized caller completes cleanly.
	fp.converging.Store(false)
	require.Equal(t, http.StatusOK, <-authDone)
}
