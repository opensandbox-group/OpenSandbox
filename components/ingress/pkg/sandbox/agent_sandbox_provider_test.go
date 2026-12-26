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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// buildUnstructuredSandbox creates a minimal unstructured Sandbox object.
func buildUnstructuredSandbox(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agents.x-k8s.io/v1beta1",
			"kind":       "Sandbox",
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
			},
			"spec": map[string]any{
				"podTemplate": map[string]any{
					"spec": map[string]any{
						"containers": []any{},
					},
					"metadata": map[string]any{},
				},
			},
		},
	}
}

func TestAgentSandboxProvider_Start_Success(t *testing.T) {
	namespace := "test-ns"

	obj := buildUnstructuredSandbox("demo", namespace)
	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    "agents.x-k8s.io",
		Version:  "v1beta1",
		Resource: "sandboxes",
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)
	// Register explicitly: the fake client's plural guessing does not produce "sandboxes".
	assert.NoError(t, fakeDyn.Tracker().Create(gvr, obj, namespace))

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)
	assert.Equal(t, gvr, provider.gvr)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err = provider.Start(ctx)
	assert.NoError(t, err, "Start should succeed with fake dynamic informer")

	key := obj.GetNamespace() + "/" + obj.GetName()
	_, exists, _ := provider.informer.GetStore().GetByKey(key)
	assert.True(t, exists, "informer should list v1beta1 objects into its cache")
	assert.Eventually(t, func() bool {
		listed, watched := false, false
		for _, action := range fakeDyn.Actions() {
			assert.Equal(t, gvr, action.GetResource())
			listed = listed || action.GetVerb() == "list"
			watched = watched || action.GetVerb() == "watch"
		}
		return listed && watched
	}, time.Second, 10*time.Millisecond)
}

func TestAgentSandboxProvider_Start_ContextCancelled(t *testing.T) {
	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before start

	err = provider.Start(ctx)
	assert.Error(t, err, "Start should fail when context already cancelled")
}

func TestAgentSandboxProvider_GetEndpoint_ServiceFQDN(t *testing.T) {
	namespace := "test-ns"
	obj := buildUnstructuredSandbox("demo", namespace)
	obj.Object["status"] = map[string]any{
		"serviceFQDN": "sandbox.demo.svc.cluster.local",
		"conditions": []any{
			map[string]any{
				"type":   "Ready",
				"status": "True",
			},
		},
	}

	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = provider.Start(ctx)
	assert.NoError(t, err)

	// Seed store
	err = provider.informer.GetStore().Add(obj)
	assert.NoError(t, err)

	endpoint, err := provider.getEndpoint("demo")
	assert.NoError(t, err)
	assert.Equal(t, "sandbox.demo.svc.cluster.local", endpoint.Endpoint)
}

func TestAgentSandboxProvider_GetEndpoint_NotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = provider.Start(ctx)
	assert.NoError(t, err)

	_, err = provider.getEndpoint("missing")
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrSandboxNotFound))
}

func TestAgentSandboxProvider_GetEndpoint_NoServiceFQDN(t *testing.T) {
	namespace := "test-ns"
	obj := buildUnstructuredSandbox("demo", namespace)
	obj.Object["status"] = map[string]any{}

	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = provider.Start(ctx)
	assert.NoError(t, err)

	// Seed store
	err = provider.informer.GetStore().Add(obj)
	assert.NoError(t, err)

	_, err = provider.getEndpoint("demo")
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrSandboxNotReady))
}

func TestAgentSandboxProvider_GetEndpoint_NotReadyCondition(t *testing.T) {
	namespace := "test-ns"
	obj := buildUnstructuredSandbox("demo", namespace)
	obj.Object["status"] = map[string]any{
		"serviceFQDN": "sandbox.demo.svc.cluster.local",
		"conditions": []any{
			map[string]any{
				"type":    "Ready",
				"status":  "False",
				"reason":  "DependenciesNotReady",
				"message": "Pod not ready",
			},
		},
	}

	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = provider.Start(ctx)
	assert.NoError(t, err)

	// Seed store
	err = provider.informer.GetStore().Add(obj)
	assert.NoError(t, err)

	_, err = provider.getEndpoint("demo")
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrSandboxNotReady))
}

func TestAgentSandboxProvider_GetEndpoint_GlobalWatchAcrossNamespaces(t *testing.T) {
	actualNamespace := "another-ns"
	obj := buildUnstructuredSandbox("demo", actualNamespace)
	obj.Object["status"] = map[string]any{
		"serviceFQDN": "sandbox.demo.svc.cluster.local",
		"conditions": []any{
			map[string]any{
				"type":   "Ready",
				"status": "True",
			},
		},
	}

	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)
	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, provider.Start(ctx))
	assert.NoError(t, provider.informer.GetStore().Add(obj))

	endpoint, err := provider.getEndpoint("demo")
	assert.NoError(t, err)
	assert.Equal(t, "sandbox.demo.svc.cluster.local", endpoint.Endpoint)
}

func TestAgentSandboxProvider_GetEndpoint_AmbiguousAcrossNamespaces(t *testing.T) {
	name := "demo"
	first := buildUnstructuredSandbox(name, "ns-a")
	first.Object["status"] = map[string]any{
		"serviceFQDN": "sandbox.demo.ns-a.svc.cluster.local",
		"conditions": []any{
			map[string]any{
				"type":   "Ready",
				"status": "True",
			},
		},
	}
	second := buildUnstructuredSandbox(name, "ns-b")
	second.Object["status"] = map[string]any{
		"serviceFQDN": "sandbox.demo.ns-b.svc.cluster.local",
		"conditions": []any{
			map[string]any{
				"type":   "Ready",
				"status": "True",
			},
		},
	}

	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			gvr: "SandboxList",
		},
	)
	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, provider.Start(ctx))
	assert.NoError(t, provider.informer.GetStore().Add(first))
	assert.NoError(t, provider.informer.GetStore().Add(second))

	_, err = provider.getEndpoint(name)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ambiguous sandbox id")
}

func TestToDNS1035Label_HashOnSymbolOnlyIDs(t *testing.T) {
	name1 := toDNS1035Label("!!!", agentSandboxNamePrefix)
	name2 := toDNS1035Label("???", agentSandboxNamePrefix)

	assert.NotEqual(t, name1, name2)
	assert.Regexp(t, `^sandbox-[0-9a-f]{8}$`, name1)
	assert.Regexp(t, `^sandbox-[0-9a-f]{8}$`, name2)
}

func TestToDNS1035Label_PrefixesDigitStart(t *testing.T) {
	name := toDNS1035Label("1234", agentSandboxNamePrefix)
	assert.Equal(t, "sandbox-1234", name)
}

func TestToDNS1035Label_TruncatesWithHashSuffix(t *testing.T) {
	input := "A" + strings.Repeat("b", 100)
	name := toDNS1035Label(input, agentSandboxNamePrefix)

	assert.LessOrEqual(t, len(name), 63)
	assert.Regexp(t, `^[a-z][a-z0-9-]*$`, name)
	assert.Regexp(t, `[0-9a-f]{8}$`, name)
}

func TestAgentSandboxProvider_StatelessAndLegacySecureAccess(t *testing.T) {
	readyStatus := func(fqdn string) map[string]any {
		return map[string]any{
			"serviceFQDN": fqdn,
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
			},
		}
	}

	// Numeric sandbox ID "12345" normalizes to CR metadata.name "sandbox-12345".
	stateless := buildUnstructuredSandbox("sandbox-12345", "tenant-a")
	stateless.SetUID("550e8400-e29b-41d4-a716-446655440000")
	stateless.SetAnnotations(map[string]string{
		AnnotationSecureAccess: "v1:a",
		AnnotationAccessToken:  "legacy-ignored",
	})
	stateless.Object["status"] = readyStatus("sandbox-12345.tenant-a.svc.cluster.local")

	legacy := buildUnstructuredSandbox("legacy-sb", "tenant-a")
	legacy.SetAnnotations(map[string]string{
		AnnotationAccessToken: " legacy-secret ",
	})
	legacy.Object["status"] = readyStatus("legacy-sb.tenant-a.svc.cluster.local")

	malformed := buildUnstructuredSandbox("bad-ann", "tenant-a")
	malformed.SetUID("uid-bad")
	malformed.SetAnnotations(map[string]string{
		AnnotationSecureAccess: "v9:a",
	})
	malformed.Object["status"] = readyStatus("bad-ann.tenant-a.svc.cluster.local")

	missingUID := buildUnstructuredSandbox("missing-uid", "tenant-a")
	missingUID.SetAnnotations(map[string]string{
		AnnotationSecureAccess: "v1:a",
	})
	missingUID.Object["status"] = readyStatus("missing-uid.tenant-a.svc.cluster.local")

	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{gvr: "SandboxList"},
	)
	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 30*time.Second)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, provider.Start(ctx))
	for _, item := range []*unstructured.Unstructured{stateless, legacy, malformed, missingUID} {
		assert.NoError(t, provider.informer.GetStore().Add(item))
	}

	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "12345", Port: 8080})
	assert.NoError(t, err)
	assert.Equal(t, "sandbox-12345.tenant-a.svc.cluster.local", info.Endpoint)
	assert.True(t, info.SecureAccessRequired)
	assert.Equal(t, "a", info.SecureAccessKeyID)
	assert.Equal(t, "", info.SecureAccessToken)
	assert.Equal(t, "tenant-a", info.SandboxNamespace)
	assert.Equal(t, "sandbox-12345", info.SandboxName)
	assert.Equal(t, "550e8400-e29b-41d4-a716-446655440000", info.SandboxUID)

	legacyInfo, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "legacy-sb", Port: 8080})
	assert.NoError(t, err)
	assert.False(t, legacyInfo.SecureAccessRequired)
	assert.Equal(t, "legacy-secret", legacyInfo.SecureAccessToken)
	assert.True(t, legacyInfo.AccessVerificationRequired())

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "bad-ann", Port: 8080})
	assert.True(t, errors.Is(err, ErrResolutionUnavailable))

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "missing-uid", Port: 8080})
	assert.True(t, errors.Is(err, ErrResolutionUnavailable))
}
