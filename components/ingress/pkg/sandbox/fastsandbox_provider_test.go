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
	"strings"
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
	// Uses a non-execd port so the request stays a raw port target, exercising
	// Go/Python wire parity for the port path. Execd remapping is covered by
	// TestFastSandboxProviderResolvesExecdPortByComponentName.
	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{Namespace: "tenant-a", SandboxID: "sandbox-123", Port: 8080})
	require.NoError(t, err)
	require.Equal(t, "http://fastlet:5780/v1/sandboxes/uid-123/ports/8080", info.UpstreamURL)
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
		require.Equal(t, ExecdComponentName, request.GetTarget().GetComponentName())
		require.Zero(t, request.GetTarget().GetPort())
		require.Equal(t, fastpathv2.EndpointAccessMode_CENTRAL_PROXY, request.GetAccessMode())
		require.Zero(t, request.GetExpectedGeneration())
	}
}

func TestFastSandboxProviderResolvesExecdPortByComponentName(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	resolver := &fakeFastPathResolver{now: now}
	provider := NewFastSandboxProviderWithResolver(resolver, time.Second, fastpathv2.EndpointAccessMode_CENTRAL_PROXY)
	provider.now = func() time.Time { return now }

	// The reserved execd port must be resolved by component name, because
	// FastPath rejects resolving an Infra Component's port by number.
	_, err := provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: ExecdPort})
	require.NoError(t, err)
	require.Equal(t, ExecdComponentName, resolver.requests[0].GetTarget().GetComponentName())
	require.Zero(t, resolver.requests[0].GetTarget().GetPort())

	// Any other port stays a raw port target.
	_, err = provider.ResolveEndpoint(context.Background(), EndpointTarget{Namespace: "tenant-a", SandboxID: "sb", Port: 8080})
	require.NoError(t, err)
	require.Equal(t, uint32(8080), resolver.requests[1].GetTarget().GetPort())
	require.Empty(t, resolver.requests[1].GetTarget().GetComponentName())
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
