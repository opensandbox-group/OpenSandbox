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

package sandbox

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type fakeFastPathResolver struct {
	requests []*fastpathv2.ResolveEndpointRequest
	now      time.Time
}

type wireFastPathService struct {
	fastpathv2.UnimplementedFastPathServiceServer
	request  []byte
	response *fastpathv2.ResolveEndpointResponse
}

func (s *wireFastPathService) ResolveEndpoint(_ context.Context, request *fastpathv2.ResolveEndpointRequest) (*fastpathv2.ResolveEndpointResponse, error) {
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		return nil, err
	}
	if hex.EncodeToString(encoded) != hex.EncodeToString(s.request) {
		return nil, status.Error(codes.InvalidArgument, "request does not match Python wire fixture")
	}
	return s.response, nil
}

func TestFastSandboxProviderMatchesPythonWireContractOverGRPC(t *testing.T) {
	fixtureBytes, err := os.ReadFile("../fastpath/v2/testdata/resolve_endpoint.json")
	require.NoError(t, err)
	var fixture map[string]string
	require.NoError(t, json.Unmarshal(fixtureBytes, &fixture))
	requestBytes, err := hex.DecodeString(fixture["request_hex"])
	require.NoError(t, err)
	responseBytes, err := hex.DecodeString(fixture["response_hex"])
	require.NoError(t, err)
	response := &fastpathv2.ResolveEndpointResponse{}
	require.NoError(t, proto.Unmarshal(responseBytes, response))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	auth, transport := fastPathTestAuth(t)
	server := grpc.NewServer(grpc.Creds(transport), grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer test-caller" {
			return nil, status.Error(codes.Unauthenticated, "caller required")
		}
		return handler(ctx, req)
	}))
	fastpathv2.RegisterFastPathServiceServer(server, &wireFastPathService{request: requestBytes, response: response})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	provider, err := NewFastSandboxProvider(listener.Addr().String(), time.Second, "direct-fastlet-proxy", auth)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	provider.now = func() time.Time { return time.Unix(2_000_000_000, 0) }
	require.NoError(t, provider.Start(ctx))
	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{Namespace: "tenant-a", SandboxID: "sandbox-123", Port: ExecdPort})
	require.NoError(t, err)
	require.Equal(t, "http://fastlet:5780/v1/sandboxes/uid-123/ports/44772", info.UpstreamURL)
	require.Equal(t, "issued-credential", info.UpstreamHeaders.Get(FastSandboxCredential))
	require.Equal(t, time.Unix(2_000_000_060, 0), info.ExpiresAt)
}

func TestFastSandboxProviderStartRequiresCallerCredential(t *testing.T) {
	auth, transport := fastPathTestAuth(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(transport))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	provider, err := NewFastSandboxProvider(listener.Addr().String(), time.Second, "direct-fastlet-proxy", auth)
	require.NoError(t, err)
	provider.tokens.retry = time.Now().Add(time.Hour)
	require.ErrorContains(t, provider.Start(t.Context()), "caller credential preflight")
}

func TestFastSandboxProviderExplicitAuthDisabledDialsPlaintext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	provider, err := NewFastSandboxProvider(listener.Addr().String(), time.Second, "direct-fastlet-proxy", FastPathAuthConfig{Disabled: true})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, provider.Start(ctx))
}

func TestFastSandboxProviderMapsUnreadyPreconditionToRetryableError(t *testing.T) {
	err := mapFastPathError(status.Error(codes.FailedPrecondition, "Sandbox interaction is not Ready"))
	require.ErrorIs(t, err, ErrSandboxNotReady)
}

func (f *fakeFastPathResolver) ResolveEndpoint(_ context.Context, request *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
	f.requests = append(f.requests, request)
	namespace := request.GetSandbox().GetNamespacedName().GetNamespace()
	return &fastpathv2.ResolveEndpointResponse{
		ProxyEndpoint:        "http://sandbox-proxy:8080/v2/" + namespace,
		RequiredHeaders:      map[string]string{FastSandboxCredential: "credential-" + namespace},
		ExpiresAtUnixSeconds: f.now.Add(time.Minute).Unix(),
	}, nil
}

func TestFastSandboxProviderMapsTargetsAndCachesByNamespace(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	resolver := &fakeFastPathResolver{now: now}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_CENTRAL_PROXY)
	provider.now = func() time.Time { return now }

	for _, namespace := range []string{"tenant-a", "tenant-b"} {
		target := EndpointTarget{Namespace: namespace, SandboxID: "same-id", Port: ExecdPort}
		info, err := provider.ResolveEndpoint(context.Background(), target)
		require.NoError(t, err)
		require.Equal(t, "credential-"+namespace, info.UpstreamHeaders.Get(FastSandboxCredential))
		_, err = provider.ResolveEndpoint(context.Background(), target)
		require.NoError(t, err)
	}

	require.Len(t, resolver.requests, 2)
	for _, request := range resolver.requests {
		require.Equal(t, uint32(ExecdPort), request.GetTarget().GetPort())
		require.Empty(t, request.GetTarget().GetComponentName())
		require.Equal(t, fastpathv2.EndpointAccessMode_CENTRAL_PROXY, request.GetAccessMode())
		require.Zero(t, request.GetExpectedGeneration())
	}
}

func TestFastSandboxProviderUsesRawPortAndRefreshesNearExpiry(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	resolver := &fakeFastPathResolver{now: now}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	target := EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: 8080}

	_, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.Equal(t, uint32(8080), resolver.requests[0].GetTarget().GetPort())
	require.Equal(t, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY, resolver.requests[0].GetAccessMode())

	now = now.Add(56 * time.Second)
	resolver.now = now
	_, err = provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.Len(t, resolver.requests, 2)
}

func TestFastSandboxProviderSweepRemovesExpiredEntries(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	resolver := &fakeFastPathResolver{now: now}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	oldTarget := EndpointTarget{Namespace: "tenant-a", SandboxID: "old", Port: 8080}
	newTarget := EndpointTarget{Namespace: "tenant-a", SandboxID: "new", Port: 8080}

	_, err := provider.ResolveEndpoint(context.Background(), oldTarget)
	require.NoError(t, err)
	now = now.Add(56 * time.Second)
	resolver.now = now
	_, err = provider.ResolveEndpoint(context.Background(), newTarget)
	require.NoError(t, err)
	provider.sweepExpired(now)

	require.NotContains(t, provider.cache, oldTarget)
	require.Contains(t, provider.cache, newTarget)
}

func TestFastSandboxProviderInvalidateIfCurrentPreservesReplacement(t *testing.T) {
	resolver := &fakeFastPathResolver{now: time.Unix(2_000_000_000, 0)}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	target := EndpointTarget{Namespace: "tenant-a", SandboxID: "sandbox", Port: ExecdPort}
	old := EndpointInfo{
		UpstreamURL:     "http://old-fastlet:5780/route",
		UpstreamHeaders: http.Header{FastSandboxCredential: {"old-credential"}},
	}
	current := EndpointInfo{
		UpstreamURL:     "http://new-fastlet:5780/route",
		UpstreamHeaders: http.Header{FastSandboxCredential: {"new-credential"}},
	}
	provider.cache[target] = current

	provider.InvalidateIfCurrent(target, old)
	require.Equal(t, current, provider.cache[target])
	provider.InvalidateIfCurrent(target, current)
	require.NotContains(t, provider.cache, target)
}

func TestFastSandboxProviderMarksCachedEndpointsFromCache(t *testing.T) {
	resolver := &fakeFastPathResolver{now: time.Unix(2_000_000_000, 0)}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return resolver.now }
	target := EndpointTarget{Namespace: "tenant-a", SandboxID: "sandbox", Port: ExecdPort}

	first, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.False(t, first.FromCache)
	require.False(t, provider.cache[target].FromCache)

	second, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.True(t, second.FromCache)
	require.False(t, provider.cache[target].FromCache)

	provider.InvalidateIfCurrent(target, *second)
	third, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.False(t, third.FromCache)
}

func TestWaitForFastPathReady(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(server.Stop)

	connection, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, waitForFastPathReady(ctx, connection))
}

func TestWaitForFastPathReadyTimesOut(t *testing.T) {
	connection, err := grpc.NewClient("passthrough:///127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, waitForFastPathReady(ctx, connection), context.DeadlineExceeded)
}

func TestFastSandboxProviderRejectsPhase1aEgressWithoutRPC(t *testing.T) {
	resolver := &fakeFastPathResolver{now: time.Now()}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_CENTRAL_PROXY)
	_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: EgressPort})
	require.ErrorIs(t, err, ErrTargetUnsupported)
	require.Empty(t, resolver.requests)
}

func TestFastSandboxProviderRejectsMissingCredential(t *testing.T) {
	resolver := fastPathResolverFunc(func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://sandbox-proxy:8080/v2/sandbox",
			ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
		}, nil
	})
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_CENTRAL_PROXY)
	_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: 8080})
	require.EqualError(t, err, "FastPath returned an invalid route credential")
	detailed := err.(interface{ InternalCause() error })
	require.EqualError(t, detailed.InternalCause(), fmt.Sprintf("FastPath response is missing %s", FastSandboxCredential))
}

func TestFastSandboxProviderAcceptsCaseInsensitiveCredentialHeader(t *testing.T) {
	resolver := fastPathResolverFunc(func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v2/sandboxes/uid/components/execd",
			RequiredHeaders:      map[string]string{"x-fast-sandbox-route-credential": "credential"},
			ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
		}, nil
	})
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	info, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: ExecdPort})
	require.NoError(t, err)
	require.Equal(t, "credential", info.UpstreamHeaders.Get(FastSandboxCredential))
}

func TestFastSandboxProviderRejectsDuplicateCredentialHeaders(t *testing.T) {
	resolver := fastPathResolverFunc(func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint: "http://fastlet-proxy:5780/v2/sandboxes/uid/components/execd",
			RequiredHeaders: map[string]string{
				FastSandboxCredential:             "credential",
				"x-fast-sandbox-route-credential": "",
			},
			ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
		}, nil
	})
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: ExecdPort})
	require.EqualError(t, err, "FastPath returned duplicate route credentials")
}

func TestFastSandboxProviderRejectsUnsupportedRequiredHeaders(t *testing.T) {
	for _, header := range []string{"Host", "Authorization"} {
		t.Run(header, func(t *testing.T) {
			resolver := fastPathResolverFunc(func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
				return &fastpathv2.ResolveEndpointResponse{
					ProxyEndpoint: "http://fastlet-proxy:5780/v2/sandboxes/uid/components/execd",
					RequiredHeaders: map[string]string{
						FastSandboxCredential: "credential",
						header:                "unexpected",
					},
					ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
				}, nil
			})
			provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
			_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: ExecdPort})
			require.EqualError(t, err, "FastPath returned unsupported required headers")
			detailed := err.(interface{ InternalCause() error })
			require.Contains(t, detailed.InternalCause().Error(), header)
		})
	}
}

func TestFastSandboxProviderRejectsNearExpiryCredential(t *testing.T) {
	resolver := fastPathResolverFunc(func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v2/sandboxes/uid/components/execd",
			RequiredHeaders:      map[string]string{FastSandboxCredential: "credential"},
			ExpiresAtUnixSeconds: time.Now().Add(3 * time.Second).Unix(),
		}, nil
	})
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: ExecdPort})
	require.EqualError(t, err, "FastPath returned an expired or near-expiry route credential")
}

func TestMapFastPathErrorDoesNotExposeInternalDetails(t *testing.T) {
	internalDetail := "dial tcp 10.0.3.17:9090: connect: connection refused"
	err := mapFastPathError(status.Error(codes.Unavailable, internalDetail))
	require.ErrorIs(t, err, ErrSandboxNotReady)
	require.NotContains(t, err.Error(), internalDetail)
	detailed, ok := err.(interface{ InternalCause() error })
	require.True(t, ok)
	require.Contains(t, detailed.InternalCause().Error(), internalDetail)

	timeoutErr := mapFastPathError(status.Error(codes.DeadlineExceeded, internalDetail))
	require.ErrorIs(t, timeoutErr, ErrResolutionUnavailable)
	require.NotErrorIs(t, timeoutErr, ErrSandboxNotReady)
	require.NotContains(t, timeoutErr.Error(), internalDetail)

	err = mapFastPathError(status.Error(codes.Internal, internalDetail))
	require.False(t, strings.Contains(err.Error(), internalDetail))
}

func TestFastSandboxProviderDoesNotExposeInvalidProxyEndpoint(t *testing.T) {
	for _, internalEndpoint := range []string{"http://10.0.3.17:5780/%zz", "/missing-authority"} {
		t.Run(internalEndpoint, func(t *testing.T) {
			resolver := fastPathResolverFunc(func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
				return &fastpathv2.ResolveEndpointResponse{
					ProxyEndpoint:        internalEndpoint,
					RequiredHeaders:      map[string]string{FastSandboxCredential: "credential"},
					ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
				}, nil
			})
			provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
			_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: ExecdPort})
			require.EqualError(t, err, "FastPath returned an invalid proxy endpoint")
			detailed := err.(interface{ InternalCause() error })
			require.Contains(t, detailed.InternalCause().Error(), internalEndpoint)
			require.NotContains(t, detailed.InternalCause().Error(), "%!w")
		})
	}
}

func TestNewFastSandboxProviderRejectsUnknownAccessMode(t *testing.T) {
	_, err := NewFastSandboxProvider("fastpath:9090", time.Second, "unknown", FastPathAuthConfig{})
	require.EqualError(t, err, `unsupported FastPath access mode "unknown"`)
}

func TestParseFastPathAccessMode(t *testing.T) {
	for value, expected := range map[string]fastpathv2.EndpointAccessMode{
		"central-proxy":        fastpathv2.EndpointAccessMode_CENTRAL_PROXY,
		"direct-fastlet-proxy": fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY,
	} {
		actual, err := parseFastPathAccessMode(value)
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	}
}

type fastPathResolverFunc func(context.Context, *fastpathv2.ResolveEndpointRequest, ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error)

func (f fastPathResolverFunc) ResolveEndpoint(ctx context.Context, request *fastpathv2.ResolveEndpointRequest, options ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
	return f(ctx, request, options...)
}

func inflightWaiters(provider *FastSandboxProvider, target EndpointTarget) int {
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	if f := provider.inflight[target]; f != nil {
		return f.waiters
	}
	return 0
}

func TestFastSandboxProviderCoalescesConcurrentColdMissAndRefresh(t *testing.T) {
	const callers = 100
	var nowMu sync.RWMutex
	now := time.Unix(2_000_000_000, 0)
	currentNow := func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return now
	}

	var rpcCalls atomic.Int32
	enteredCh := make(chan chan struct{}, 4)
	resolver := fastPathResolverFunc(func(ctx context.Context, req *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		callNum := rpcCalls.Add(1)
		release := make(chan struct{})
		enteredCh <- release
		select {
		case <-release:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        fmt.Sprintf("http://fastlet-proxy:5780/v1/sandboxes/%s/gen-%d", req.GetSandbox().GetNamespacedName().GetName(), callNum),
			RequiredHeaders:      map[string]string{FastSandboxCredential: fmt.Sprintf("cred-gen-%d", callNum)},
			ExpiresAtUnixSeconds: currentNow().Add(time.Minute).Unix(),
		}, nil
	})

	provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = currentNow
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-coalesce", Port: ExecdPort}

	runWave := func(expectedCred string) {
		results := make([]*EndpointInfo, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := range callers {
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = provider.ResolveEndpoint(context.Background(), target)
			}(i)
		}
		release := <-enteredCh
		require.Eventually(t, func() bool {
			return inflightWaiters(provider, target) == callers
		}, 2*time.Second, 100*time.Microsecond)
		close(release)
		wg.Wait()

		for i := range callers {
			require.NoError(t, errs[i])
			require.NotNil(t, results[i])
			require.Equal(t, expectedCred, results[i].UpstreamHeaders.Get(FastSandboxCredential))
			if i > 0 {
				require.NotSame(t, results[0], results[i])
			}
		}
	}

	// Phase 1: 100 concurrent callers on a cold route cache miss -> 1 RPC.
	runWave("cred-gen-1")
	require.Equal(t, int32(1), rpcCalls.Load())

	// Phase 2: advance into the final 5-second pre-expiry refresh window -> 1 refresh RPC.
	nowMu.Lock()
	now = now.Add(56 * time.Second)
	nowMu.Unlock()
	runWave("cred-gen-2")
	require.Equal(t, int32(2), rpcCalls.Load())
}

func TestFastSandboxProviderIsolatesSingleWaiterCancellation(t *testing.T) {
	const totalCallers = 100
	now := time.Unix(2_000_000_000, 0)
	var rpcCalls atomic.Int32
	rpcEntered := make(chan struct{})
	releaseRPC := make(chan struct{})
	var rpcCtxCanceled atomic.Bool

	resolver := fastPathResolverFunc(func(ctx context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		rpcCalls.Add(1)
		close(rpcEntered)
		<-releaseRPC
		if ctx.Err() != nil {
			rpcCtxCanceled.Store(true)
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v1/sandboxes/sb-cancel-one",
			RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-shared"},
			ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
		}, nil
	})

	provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-cancel-one", Port: 8080}

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstErrCh := make(chan error, 1)
	go func() {
		_, err := provider.ResolveEndpoint(firstCtx, target)
		firstErrCh <- err
	}()
	<-rpcEntered

	coResults := make([]*EndpointInfo, totalCallers-1)
	coErrs := make([]error, totalCallers-1)
	var wg sync.WaitGroup
	wg.Add(totalCallers - 1)
	for i := range totalCallers - 1 {
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			coResults[idx], coErrs[idx] = provider.ResolveEndpoint(ctx, target)
		}(i)
	}
	require.Eventually(t, func() bool {
		return inflightWaiters(provider, target) == totalCallers
	}, 2*time.Second, 100*time.Microsecond)

	// Cancel the starter while 99 co-waiters are still parked on the flight.
	cancelFirst()
	require.ErrorIs(t, <-firstErrCh, context.Canceled)
	require.Equal(t, totalCallers-1, inflightWaiters(provider, target))

	close(releaseRPC)
	wg.Wait()

	require.False(t, rpcCtxCanceled.Load())
	require.Equal(t, int32(1), rpcCalls.Load())
	for i := range totalCallers - 1 {
		require.NoError(t, coErrs[i])
		require.Equal(t, "cred-shared", coResults[i].UpstreamHeaders.Get(FastSandboxCredential))
	}
}

func TestFastSandboxProviderCancelsSharedRPCWhenAllWaitersCancel(t *testing.T) {
	const callers = 20
	now := time.Unix(2_000_000_000, 0)
	var rpcCalls atomic.Int32
	rpcEntered := make(chan struct{})
	rpcCanceled := make(chan struct{})

	resolver := fastPathResolverFunc(func(ctx context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		if rpcCalls.Add(1) == 1 {
			close(rpcEntered)
			<-ctx.Done()
			close(rpcCanceled)
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v1/sandboxes/sb-cancel-all",
			RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-fresh"},
			ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
		}, nil
	})

	provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-cancel-all", Port: 8080}

	cancels := make([]context.CancelFunc, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := range callers {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		go func(idx int, reqCtx context.Context) {
			defer wg.Done()
			_, errs[idx] = provider.ResolveEndpoint(reqCtx, target)
		}(i, ctx)
	}

	<-rpcEntered
	require.Eventually(t, func() bool {
		return inflightWaiters(provider, target) == callers
	}, 2*time.Second, 100*time.Microsecond)

	// Cancelling 19 of 20 waiters must keep the upstream RPC alive.
	for i := range callers - 1 {
		cancels[i]()
	}
	require.Eventually(t, func() bool {
		return inflightWaiters(provider, target) == 1
	}, 2*time.Second, 100*time.Microsecond)
	select {
	case <-rpcCanceled:
		t.Fatal("shared RPC canceled while one waiter remained")
	default:
	}

	// Cancelling the final waiter cancels the shared RPC context promptly.
	cancels[callers-1]()
	select {
	case <-rpcCanceled:
	case <-time.After(time.Second):
		t.Fatal("shared RPC context was not canceled after all waiters detached")
	}
	wg.Wait()
	for i := range callers {
		require.ErrorIs(t, errs[i], context.Canceled)
	}
	require.Zero(t, inflightWaiters(provider, target))

	// A subsequent request starts a clean new flight and populates the cache.
	info, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.Equal(t, "cred-fresh", info.UpstreamHeaders.Get(FastSandboxCredential))
	require.Equal(t, int32(2), rpcCalls.Load())
}

func TestFastSandboxProviderSharesTransientErrorWithoutNegativeCaching(t *testing.T) {
	const callers = 50
	now := time.Unix(2_000_000_000, 0)
	var rpcCalls atomic.Int32
	rpcEntered := make(chan struct{})
	releaseRPC := make(chan struct{})

	resolver := fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		if rpcCalls.Add(1) == 1 {
			close(rpcEntered)
			<-releaseRPC
			return nil, status.Error(codes.FailedPrecondition, "sandbox paused")
		}
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v1/sandboxes/sb-recover",
			RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-recovered"},
			ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
		}, nil
	})

	provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-recover", Port: ExecdPort}

	errs := make([]error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = provider.ResolveEndpoint(context.Background(), target)
		}(i)
	}

	<-rpcEntered
	require.Eventually(t, func() bool {
		return inflightWaiters(provider, target) == callers
	}, 2*time.Second, 100*time.Microsecond)
	close(releaseRPC)
	wg.Wait()

	require.Equal(t, int32(1), rpcCalls.Load())
	for i := range callers {
		require.ErrorIs(t, errs[i], ErrSandboxNotReady)
	}
	provider.mu.RLock()
	require.Empty(t, provider.cache)
	require.Empty(t, provider.inflight)
	provider.mu.RUnlock()

	// Next request (e.g. post-wake re-resolve) retries immediately and succeeds.
	info, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.Equal(t, "cred-recovered", info.UpstreamHeaders.Get(FastSandboxCredential))
	require.Equal(t, int32(2), rpcCalls.Load())
}

func TestFastSandboxProviderIsolatesDistinctEndpointTargets(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	blockedTarget := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-1", Port: 8080}
	blockedEntered := make(chan struct{})
	releaseBlocked := make(chan struct{})

	resolver := fastPathResolverFunc(func(_ context.Context, req *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		ns := req.GetSandbox().GetNamespacedName().GetNamespace()
		sb := req.GetSandbox().GetNamespacedName().GetName()
		port := req.GetTarget().GetPort()
		if ns == blockedTarget.Namespace && sb == blockedTarget.SandboxID && int(port) == blockedTarget.Port {
			close(blockedEntered)
			<-releaseBlocked
		}
		key := fmt.Sprintf("%s-%s-%d", ns, sb, port)
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v1/" + key,
			RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-" + key},
			ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
		}, nil
	})

	provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }

	blockedErr := make(chan error, 1)
	go func() {
		_, err := provider.ResolveEndpoint(context.Background(), blockedTarget)
		blockedErr <- err
	}()
	<-blockedEntered

	// Distinct namespace, distinct sandbox ID, and distinct port must resolve independently.
	distinct := []struct {
		target EndpointTarget
		cred   string
	}{
		{EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-b", SandboxID: "sb-1", Port: 8080}, "cred-tenant-b-sb-1-8080"},
		{EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-2", Port: 8080}, "cred-tenant-a-sb-2-8080"},
		{EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-1", Port: ExecdPort}, "cred-tenant-a-sb-1-44772"},
	}
	for _, tc := range distinct {
		info, err := provider.ResolveEndpoint(context.Background(), tc.target)
		require.NoError(t, err)
		require.Equal(t, tc.cred, info.UpstreamHeaders.Get(FastSandboxCredential))
	}

	close(releaseBlocked)
	require.NoError(t, <-blockedErr)
}

func TestFastSandboxProviderInvalidateDuringFlightSkipsStaleCacheWrite(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	var rpcCalls atomic.Int32
	rpcEntered := make(chan struct{})
	releaseRPC := make(chan struct{})

	resolver := fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		n := rpcCalls.Add(1)
		if n == 1 {
			close(rpcEntered)
			<-releaseRPC
		}
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        fmt.Sprintf("http://fastlet-proxy:5780/v1/gen-%d", n),
			RequiredHeaders:      map[string]string{FastSandboxCredential: fmt.Sprintf("cred-%d", n)},
			ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
		}, nil
	})

	provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-inv", Port: 8080}

	firstDone := make(chan error, 1)
	go func() {
		_, err := provider.ResolveEndpoint(context.Background(), target)
		firstDone <- err
	}()
	<-rpcEntered

	provider.Invalidate(target)
	close(releaseRPC)
	require.NoError(t, <-firstDone)

	provider.mu.RLock()
	_, cached := provider.cache[target]
	provider.mu.RUnlock()
	require.False(t, cached)

	info, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.Equal(t, "cred-2", info.UpstreamHeaders.Get(FastSandboxCredential))
}

func TestFastSandboxProviderInvalidateStartsFreshFlightWhileStaleFlightRetires(t *testing.T) {
	for _, tc := range []struct {
		name               string
		staleFinishesFirst bool
	}{
		{name: "stale_flight_finishes_before_fresh_flight", staleFinishesFirst: true},
		{name: "fresh_flight_caches_before_stale_flight_retires", staleFinishesFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(2_000_000_000, 0)
			var rpcCalls atomic.Int32
			rpc1Entered := make(chan struct{})
			releaseRPC1 := make(chan struct{})
			rpc2Entered := make(chan struct{})
			releaseRPC2 := make(chan struct{})

			resolver := fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
				switch rpcCalls.Add(1) {
				case 1:
					close(rpc1Entered)
					<-releaseRPC1
					return &fastpathv2.ResolveEndpointResponse{
						ProxyEndpoint:        "http://10.0.0.1:5780/v1/sandboxes/sb-inv-fresh",
						RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-stale"},
						ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
					}, nil
				case 2:
					close(rpc2Entered)
					<-releaseRPC2
					return &fastpathv2.ResolveEndpointResponse{
						ProxyEndpoint:        "http://10.0.0.2:5780/v1/sandboxes/sb-inv-fresh",
						RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-fresh"},
						ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
					}, nil
				default:
					t.Fatal("unexpected third ResolveEndpoint RPC")
					return nil, nil
				}
			})

			provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
			provider.now = func() time.Time { return now }
			target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-inv-fresh", Port: 8080}

			type result struct {
				info *EndpointInfo
				err  error
			}
			firstCh := make(chan result, 1)
			go func() {
				info, err := provider.ResolveEndpoint(context.Background(), target)
				firstCh <- result{info: info, err: err}
			}()
			<-rpc1Entered

			// Invalidate detaches flight #1 immediately while RPC #1 is still blocked.
			provider.Invalidate(target)

			secondCh := make(chan result, 1)
			go func() {
				info, err := provider.ResolveEndpoint(context.Background(), target)
				secondCh <- result{info: info, err: err}
			}()
			// ResolveEndpoint #2 must start its own fresh RPC immediately without waiting on #1.
			select {
			case <-rpc2Entered:
			case <-time.After(time.Second):
				t.Fatal("post-invalidation ResolveEndpoint did not start a fresh flight")
			}

			if tc.staleFinishesFirst {
				close(releaseRPC1)
				res1 := <-firstCh
				require.NoError(t, res1.err)
				require.Equal(t, "http://10.0.0.1:5780/v1/sandboxes/sb-inv-fresh", res1.info.UpstreamURL)
				// Retiring flight #1 must not evict replacement flight #2 from p.inflight.
				require.Equal(t, 1, inflightWaiters(provider, target))

				close(releaseRPC2)
				res2 := <-secondCh
				require.NoError(t, res2.err)
				require.Equal(t, "http://10.0.0.2:5780/v1/sandboxes/sb-inv-fresh", res2.info.UpstreamURL)
			} else {
				close(releaseRPC2)
				res2 := <-secondCh
				require.NoError(t, res2.err)
				require.Equal(t, "http://10.0.0.2:5780/v1/sandboxes/sb-inv-fresh", res2.info.UpstreamURL)

				close(releaseRPC1)
				res1 := <-firstCh
				require.NoError(t, res1.err)
				require.Equal(t, "http://10.0.0.1:5780/v1/sandboxes/sb-inv-fresh", res1.info.UpstreamURL)
			}

			require.Equal(t, int32(2), rpcCalls.Load())
			provider.mu.RLock()
			cached, ok := provider.cache[target]
			_, stillInflight := provider.inflight[target]
			provider.mu.RUnlock()
			require.True(t, ok)
			require.False(t, stillInflight)
			require.Equal(t, "http://10.0.0.2:5780/v1/sandboxes/sb-inv-fresh", cached.UpstreamURL)
			require.Equal(t, "cred-fresh", cached.UpstreamHeaders.Get(FastSandboxCredential))

			// Subsequent call is served from cache with 10.0.0.2 (no extra RPC).
			info3, err := provider.ResolveEndpoint(context.Background(), target)
			require.NoError(t, err)
			require.Equal(t, "http://10.0.0.2:5780/v1/sandboxes/sb-inv-fresh", info3.UpstreamURL)
			require.Equal(t, int32(2), rpcCalls.Load())
		})
	}
}

func TestFastSandboxProviderInvalidateIfCurrentDuringFlight(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-inv-cur", Port: 8080}
	stale := EndpointInfo{
		UpstreamURL:     "http://fastlet-proxy:5780/v1/route",
		UpstreamHeaders: http.Header{FastSandboxCredential: {"cred-stale"}},
	}

	t.Run("skips_cache_write_for_matching_stale_route", func(t *testing.T) {
		var rpcCalls atomic.Int32
		rpcEntered := make(chan struct{})
		releaseRPC := make(chan struct{})

		resolver := fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
			switch rpcCalls.Add(1) {
			case 1:
				close(rpcEntered)
				<-releaseRPC
				return &fastpathv2.ResolveEndpointResponse{
					ProxyEndpoint:        stale.UpstreamURL,
					RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-stale"},
					ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
				}, nil
			default:
				return &fastpathv2.ResolveEndpointResponse{
					ProxyEndpoint:        "http://fastlet-proxy:5780/v1/route",
					RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-fresh"},
					ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
				}, nil
			}
		})

		provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
		provider.now = func() time.Time { return now }

		type resolveResult struct {
			info *EndpointInfo
			err  error
		}
		firstDone := make(chan resolveResult, 1)
		go func() {
			info, err := provider.ResolveEndpoint(context.Background(), target)
			firstDone <- resolveResult{info: info, err: err}
		}()
		<-rpcEntered

		provider.InvalidateIfCurrent(target, stale)
		close(releaseRPC)
		first := <-firstDone
		require.NoError(t, first.err)
		require.Equal(t, "cred-stale", first.info.UpstreamHeaders.Get(FastSandboxCredential))

		provider.mu.RLock()
		_, cached := provider.cache[target]
		provider.mu.RUnlock()
		require.False(t, cached)

		next, err := provider.ResolveEndpoint(context.Background(), target)
		require.NoError(t, err)
		require.False(t, next.FromCache)
		require.Equal(t, "cred-fresh", next.UpstreamHeaders.Get(FastSandboxCredential))
		require.Equal(t, int32(2), rpcCalls.Load())
	})

	t.Run("caches_replacement_route_resolved_by_inflight_flight", func(t *testing.T) {
		var rpcCalls atomic.Int32
		rpcEntered := make(chan struct{})
		releaseRPC := make(chan struct{})

		resolver := fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
			rpcCalls.Add(1)
			close(rpcEntered)
			<-releaseRPC
			return &fastpathv2.ResolveEndpointResponse{
				ProxyEndpoint:        stale.UpstreamURL,
				RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-fresh"},
				ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
			}, nil
		})

		provider := NewFastSandboxProviderWithResolver(resolver, 5*time.Second, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
		provider.now = func() time.Time { return now }

		type resolveResult struct {
			info *EndpointInfo
			err  error
		}
		firstDone := make(chan resolveResult, 1)
		go func() {
			info, err := provider.ResolveEndpoint(context.Background(), target)
			firstDone <- resolveResult{info: info, err: err}
		}()
		<-rpcEntered

		provider.InvalidateIfCurrent(target, stale)
		close(releaseRPC)
		first := <-firstDone
		require.NoError(t, first.err)
		require.Equal(t, "cred-fresh", first.info.UpstreamHeaders.Get(FastSandboxCredential))

		next, err := provider.ResolveEndpoint(context.Background(), target)
		require.NoError(t, err)
		require.True(t, next.FromCache)
		require.Equal(t, "cred-fresh", next.UpstreamHeaders.Get(FastSandboxCredential))
		require.Equal(t, int32(1), rpcCalls.Load())
	})
}

func TestFastPathProxyErrorClassificationAndTransientResolveRetry(t *testing.T) {
	for _, code := range []string{"stale_route", "credential_rejected", "route_unavailable"} {
		h := http.Header{FastSandboxProxyError: []string{code}}
		require.True(t, IsStaleFastPathResponse(h))
		require.False(t, IsTransientFastPathUpstreamResponse(h))
	}
	upstream := http.Header{FastSandboxProxyError: []string{"upstream_unavailable"}}
	require.False(t, IsStaleFastPathResponse(upstream))
	require.True(t, IsTransientFastPathUpstreamResponse(upstream))

	now := time.Unix(2_000_000_000, 0)
	target := EndpointTarget{RouteKind: RouteKindFastSandbox, Namespace: "tenant-a", SandboxID: "sb-retry", Port: ExecdPort}
	var calls atomic.Int32
	resolver := fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		if calls.Add(1) == 1 {
			return nil, status.Error(codes.Unavailable, "transient blip")
		}
		return &fastpathv2.ResolveEndpointResponse{
			ProxyEndpoint:        "http://fastlet-proxy:5780/v1/sandboxes/sb-retry",
			RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-ok"},
			ExpiresAtUnixSeconds: now.Add(time.Minute).Unix(),
		}, nil
	})
	provider := NewFastSandboxProviderWithResolver(resolver, 100*time.Millisecond, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	provider.now = func() time.Time { return now }
	info, err := provider.ResolveEndpoint(context.Background(), target)
	require.NoError(t, err)
	require.Equal(t, "cred-ok", info.UpstreamHeaders.Get(FastSandboxCredential))
	require.Equal(t, int32(2), calls.Load())

	// Paused/unassigned sandboxes return Unavailable("Sandbox assignment is not ready")
	// and must skip the retry delay and surface ErrSandboxNotReady for Waker.Wake.
	var pausedCalls atomic.Int32
	pausedProvider := NewFastSandboxProviderWithResolver(fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		pausedCalls.Add(1)
		return nil, status.Error(codes.Unavailable, "Sandbox assignment is not ready")
	}), 100*time.Millisecond, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	_, err = pausedProvider.ResolveEndpoint(context.Background(), target)
	require.ErrorIs(t, err, ErrSandboxNotReady)
	require.Equal(t, int32(1), pausedCalls.Load())

	var overloadCalls atomic.Int32
	overloadProvider := NewFastSandboxProviderWithResolver(fastPathResolverFunc(func(_ context.Context, _ *fastpathv2.ResolveEndpointRequest, _ ...grpc.CallOption) (*fastpathv2.ResolveEndpointResponse, error) {
		overloadCalls.Add(1)
		return nil, status.Error(codes.ResourceExhausted, "rate limited")
	}), 100*time.Millisecond, fastpathv2.EndpointAccessMode_DIRECT_FASTLET_PROXY)
	_, err = overloadProvider.ResolveEndpoint(context.Background(), target)
	require.ErrorIs(t, err, ErrResolutionUnavailable)
	require.Equal(t, int32(2), overloadCalls.Load())

	expiredCtx, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()
	require.False(t, sleepRetry(expiredCtx, 10*time.Millisecond))

	cancelMidCtx, cancelMid := context.WithCancel(context.Background())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancelMid()
	}()
	require.False(t, sleepRetry(cancelMidCtx, time.Second))
}

type benchFastPathServer struct {
	fastpathv2.UnimplementedFastPathServiceServer
	latency  time.Duration
	rpcCalls atomic.Int64
}

func (s *benchFastPathServer) ResolveEndpoint(ctx context.Context, req *fastpathv2.ResolveEndpointRequest) (*fastpathv2.ResolveEndpointResponse, error) {
	s.rpcCalls.Add(1)
	timer := time.NewTimer(s.latency)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	sbID := req.GetSandbox().GetNamespacedName().GetName()
	return &fastpathv2.ResolveEndpointResponse{
		ProxyEndpoint:        "http://fastlet-proxy:5780/v1/sandboxes/" + sbID,
		RequiredHeaders:      map[string]string{FastSandboxCredential: "cred-" + sbID},
		ExpiresAtUnixSeconds: time.Now().Add(time.Minute).Unix(),
	}, nil
}

func BenchmarkFastSandboxProviderResolveConcurrentMiss(b *testing.B) {
	for _, concurrency := range []int{10, 50, 200} {
		b.Run(fmt.Sprintf("concurrency=%d", concurrency), func(b *testing.B) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(b, err)
			srv := grpc.NewServer()
			fp := &benchFastPathServer{latency: 15 * time.Millisecond}
			fastpathv2.RegisterFastPathServiceServer(srv, fp)
			go func() { _ = srv.Serve(listener) }()
			b.Cleanup(srv.Stop)

			provider, err := NewFastSandboxProvider(listener.Addr().String(), 5*time.Second, "direct-fastlet-proxy", FastPathAuthConfig{Disabled: true})
			require.NoError(b, err)
			ctx, cancel := context.WithCancel(context.Background())
			b.Cleanup(cancel)
			require.NoError(b, provider.Start(ctx))

			// Pre-warm one RPC so channel setup is excluded from timed waves.
			_, err = provider.ResolveEndpoint(ctx, EndpointTarget{
				RouteKind: RouteKindFastSandbox,
				Namespace: "tenant-bench",
				SandboxID: "warmup",
				Port:      ExecdPort,
			})
			require.NoError(b, err)
			fp.rpcCalls.Store(0)

			latencies := make([]time.Duration, b.N*concurrency)
			b.ReportAllocs()
			b.ResetTimer()

			for wave := range b.N {
				target := EndpointTarget{
					RouteKind: RouteKindFastSandbox,
					Namespace: "tenant-bench",
					SandboxID: fmt.Sprintf("sb-%d", wave),
					Port:      ExecdPort,
				}
				startWave := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(concurrency)
				base := wave * concurrency
				for worker := range concurrency {
					go func(idx int) {
						defer wg.Done()
						<-startWave
						t0 := time.Now()
						info, resolveErr := provider.ResolveEndpoint(ctx, target)
						latencies[idx] = time.Since(t0)
						if resolveErr != nil || info == nil {
							b.Errorf("ResolveEndpoint failed: %v", resolveErr)
						}
					}(base + worker)
				}
				close(startWave)
				wg.Wait()
			}

			b.StopTimer()
			totalReqs := float64(b.N * concurrency)
			totalRPCs := fp.rpcCalls.Load()
			slices.Sort(latencies)
			p50 := latencies[len(latencies)*50/100]
			p99 := latencies[len(latencies)*99/100]
			b.ReportMetric(float64(totalRPCs), "total_rpcs")
			b.ReportMetric(float64(totalRPCs)/float64(b.N), "rpcs/wave")
			b.ReportMetric(totalReqs/b.Elapsed().Seconds(), "req/s")
			b.ReportMetric(float64(p50.Microseconds())/1000.0, "p50_ms")
			b.ReportMetric(float64(p99.Microseconds())/1000.0, "p99_ms")
		})
	}
}
