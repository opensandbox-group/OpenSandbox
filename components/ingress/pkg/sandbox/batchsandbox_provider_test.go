// Copyright 2025 The OpenSandbox Authors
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
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	fakeclientset "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/client/clientset/versioned/fake"
	informers "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/client/informers/externalversions"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/utils"
)

func TestBatchSandboxProvider_WithFakeInformer(t *testing.T) {
	namespace := "test-namespace"

	readyBatchSandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ready-sandbox",
			Namespace: namespace,
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.1", "10.0.0.2"]`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(2)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 2,
			Ready:    2,
		},
	}

	notReadyBatchSandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "not-ready-sandbox",
			Namespace: namespace,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 1,
			Ready:    0,
		},
	}

	fakeClient := fakeclientset.NewSimpleClientset(readyBatchSandbox, notReadyBatchSandbox)

	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(namespace),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()

	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	// Start informer and wait for cache sync
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := provider.Start(ctx)
	assert.NoError(t, err, "Provider should start successfully")

	// Manually add objects to informer cache (fake clientset doesn't auto-populate informer)
	err = batchSandboxInformer.Informer().GetStore().Add(readyBatchSandbox)
	assert.NoError(t, err)
	err = batchSandboxInformer.Informer().GetStore().Add(notReadyBatchSandbox)
	assert.NoError(t, err)

	t.Run("GetEndpoint from ready sandbox", func(t *testing.T) {
		endpoint, err := provider.getEndpoint("ready-sandbox")
		assert.NoError(t, err)
		assert.Equal(t, "10.0.0.1", endpoint.Endpoint, "Should return first endpoint IP")
		assert.Equal(t, "", endpoint.SecureAccessToken)
	})

	t.Run("GetEndpoint from not ready sandbox", func(t *testing.T) {
		_, err := provider.getEndpoint("not-ready-sandbox")
		assert.Error(t, err)
		assert.True(t, errors.Is(err, ErrSandboxNotReady), "Should return ErrSandboxNotReady")
		assert.Contains(t, err.Error(), "not ready")
	})

	t.Run("GetEndpoint from non-existent sandbox", func(t *testing.T) {
		_, err := provider.getEndpoint("non-existent")
		assert.Error(t, err)
		assert.True(t, errors.Is(err, ErrSandboxNotFound), "Should return ErrSandboxNotFound")
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("GetEndpoint with non-empty access-token", func(t *testing.T) {
		secureSB := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "secure-sb",
				Namespace: namespace,
				Annotations: map[string]string{
					AnnotationAccessToken:     "opaque",
					utils.AnnotationEndpoints: `["10.0.0.1"]`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				Replicas: ptr(int32(1)),
			},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				Replicas: 1,
				Ready:    1,
			},
		}
		err := batchSandboxInformer.Informer().GetStore().Add(secureSB)
		assert.NoError(t, err)
		info, err := provider.getEndpoint("secure-sb")
		assert.NoError(t, err)
		assert.Equal(t, "10.0.0.1", info.Endpoint)
		assert.Equal(t, "opaque", info.SecureAccessToken)
	})
}

func TestBatchSandboxProvider_MissingAnnotation(t *testing.T) {
	namespace := "test-namespace"

	batchSandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-annotation-sandbox",
			Namespace: namespace,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 1,
			Ready:    1,
		},
	}

	fakeClient := fakeclientset.NewSimpleClientset(batchSandbox)
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(namespace),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()

	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := provider.Start(ctx)
	assert.NoError(t, err)

	// Manually add object to informer cache
	err = batchSandboxInformer.Informer().GetStore().Add(batchSandbox)
	assert.NoError(t, err)

	_, err = provider.getEndpoint("no-annotation-sandbox")
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrSandboxNotReady), "Should return ErrSandboxNotReady")
	assert.Contains(t, err.Error(), "has no annotations")
}

func TestBatchSandboxProvider_InvalidAnnotation(t *testing.T) {
	namespace := "test-namespace"

	batchSandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "invalid-annotation-sandbox",
			Namespace: namespace,
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `invalid-json`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 1,
			Ready:    1,
		},
	}

	fakeClient := fakeclientset.NewSimpleClientset(batchSandbox)
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(namespace),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()

	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := provider.Start(ctx)
	assert.NoError(t, err)

	// Manually add object to informer cache
	err = batchSandboxInformer.Informer().GetStore().Add(batchSandbox)
	assert.NoError(t, err)

	_, err = provider.getEndpoint("invalid-annotation-sandbox")
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrSandboxNotReady), "Should return ErrSandboxNotReady")
	assert.Contains(t, err.Error(), "failed to parse")
}

func TestBatchSandboxProvider_DynamicUpdate(t *testing.T) {
	namespace := "test-namespace"

	fakeClient := fakeclientset.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(namespace),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()

	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := provider.Start(ctx)
	assert.NoError(t, err)

	_, err = provider.getEndpoint("dynamic-sandbox")
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrSandboxNotFound), "Should return ErrSandboxNotFound")
	assert.Contains(t, err.Error(), "not found")

	newBatchSandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dynamic-sandbox",
			Namespace: namespace,
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.100"]`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 1,
			Ready:    1,
		},
	}

	_, err = fakeClient.SandboxV1alpha1().BatchSandboxes(namespace).Create(
		context.Background(), newBatchSandbox, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Wait for informer to pick up the change
	assert.Eventually(t, func() bool {
		endpoint, err := provider.getEndpoint("dynamic-sandbox")
		return err == nil && endpoint.Endpoint == "10.0.0.100"
	}, 3*time.Second, 100*time.Millisecond, "Informer should eventually sync the new object")
}

func TestBatchSandboxProvider_StartCacheSyncFailure(t *testing.T) {
	namespace := "test-namespace"

	fakeClient := fakeclientset.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(namespace),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()

	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer cancel()

	// Wait for context to expire
	time.Sleep(10 * time.Millisecond)

	err := provider.Start(ctx)
	assert.Error(t, err, "Should fail when cache sync times out")
	assert.Contains(t, err.Error(), "failed to sync")
}

func TestBatchSandboxProvider_GetEndpointFromInformerCache(t *testing.T) {
	namespace := "test-namespace"

	batchSandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "missing-endpoint-sandbox",
			Namespace: namespace,
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.1"]`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 1,
			Ready:    1,
		},
	}

	fakeClient := fakeclientset.NewSimpleClientset(batchSandbox)
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(namespace),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()

	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := provider.Start(ctx)
	assert.NoError(t, err)

	// Manually add object to informer cache
	err = batchSandboxInformer.Informer().GetStore().Add(batchSandbox)
	assert.NoError(t, err)

	endpoint, err := provider.getEndpoint("missing-endpoint-sandbox")
	assert.NoError(t, err)
	assert.Equal(t, "10.0.0.1", endpoint.Endpoint)
}

func TestBatchSandboxProvider_GetEndpoint_AmbiguousAcrossNamespaces(t *testing.T) {
	namespaceA := "ns-a"
	namespaceB := "ns-b"
	sandboxName := "shared-id"

	first := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: namespaceA,
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.1"]`,
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}
	second := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: namespaceB,
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.2"]`,
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}

	fakeClient := fakeclientset.NewSimpleClientset(first, second)
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		fakeClient,
		time.Second*30,
		informers.WithNamespace(metav1.NamespaceAll),
	)
	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()
	provider := &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := provider.Start(ctx)
	assert.NoError(t, err)
	assert.NoError(t, batchSandboxInformer.Informer().GetStore().Add(first))
	assert.NoError(t, batchSandboxInformer.Informer().GetStore().Add(second))

	_, err = provider.getEndpoint(sandboxName)
	assert.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "ambiguous sandbox id"))
}

func TestNewBatchSandboxProviderWithClientUsesNameIndex(t *testing.T) {
	ready := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "indexed-sb",
			Namespace: "ns-a",
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.9"]`,
				AnnotationAccessToken:     " secret-tok ",
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}
	dupA := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "dup-sb",
			Namespace:   "ns-a",
			Annotations: map[string]string{utils.AnnotationEndpoints: `["10.0.0.1"]`},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}
	dupB := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "dup-sb",
			Namespace:   "ns-b",
			Annotations: map[string]string{utils.AnnotationEndpoints: `["10.0.0.2"]`},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}

	fakeClient := fakeclientset.NewSimpleClientset()
	provider, err := newBatchSandboxProviderWithClient(fakeClient, 30*time.Second)
	require.NoError(t, err)
	require.NotNil(t, provider.informer, "constructor must wire SharedIndexInformer")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, provider.Start(ctx))
	for _, item := range []*sandboxv1alpha1.BatchSandbox{ready, dupA, dupB} {
		require.NoError(t, provider.informer.GetStore().Add(item))
	}

	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "indexed-sb", Port: 8080})
	require.NoError(t, err)
	require.Equal(t, "10.0.0.9", info.Endpoint)
	require.Equal(t, "secret-tok", info.SecureAccessToken)

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "dup-sb", Port: 8080})
	require.ErrorContains(t, err, "ambiguous sandbox id")

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "missing-sb", Port: 8080})
	require.ErrorIs(t, err, ErrSandboxNotFound)
}

func TestProviderFactory(t *testing.T) {
	factory := NewProviderFactory(&rest.Config{Host: "https://127.0.0.1:6443"}, 30*time.Second)

	bs, err := factory.CreateProvider(ProviderTypeBatchSandbox)
	require.NoError(t, err)
	require.IsType(t, &BatchSandboxProvider{}, bs)

	as, err := factory.CreateProvider(ProviderTypeAgentSandbox)
	require.NoError(t, err)
	require.IsType(t, &AgentSandboxProvider{}, as)

	_, err = factory.CreateProvider(ProviderType("unsupported"))
	require.ErrorContains(t, err, "unsupported provider type")

	nilFactory := NewProviderFactory(nil, 30*time.Second)
	_, err = nilFactory.CreateProvider(ProviderTypeBatchSandbox)
	require.Error(t, err)
	_, err = nilFactory.CreateProvider(ProviderTypeAgentSandbox)
	require.Error(t, err)
}

func ptr(i int32) *int32 {
	return &i
}

func TestBatchSandboxProvider_StatelessSecureAccess(t *testing.T) {
	stateless := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stateless-sb",
			Namespace: "tenant-a",
			UID:       "550e8400-e29b-41d4-a716-446655440000",
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.10"]`,
				AnnotationSecureAccess:    "v1:a",
				AnnotationAccessToken:     "legacy-ignored",
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}
	malformed := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "malformed-sb",
			Namespace: "tenant-a",
			UID:       "uid-malformed",
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.11"]`,
				AnnotationSecureAccess:    "bad-value",
				AnnotationAccessToken:     "legacy-should-not-bypass",
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}
	missingUID := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-uid-sb",
			Namespace: "tenant-a",
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.0.0.12"]`,
				AnnotationSecureAccess:    "v1:a",
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{Replicas: 1, Ready: 1},
	}

	fakeClient := fakeclientset.NewSimpleClientset()
	provider, err := newBatchSandboxProviderWithClient(fakeClient, 30*time.Second)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, provider.Start(ctx))
	for _, item := range []*sandboxv1alpha1.BatchSandbox{stateless, malformed, missingUID} {
		require.NoError(t, provider.informer.GetStore().Add(item))
	}

	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "stateless-sb", Port: 8080})
	require.NoError(t, err)
	require.Equal(t, "10.0.0.10", info.Endpoint)
	require.True(t, info.SecureAccessRequired)
	require.True(t, info.AccessVerificationRequired())
	require.Equal(t, "a", info.SecureAccessKeyID)
	require.Equal(t, "", info.SecureAccessToken, "stateless annotation must take precedence over legacy token")
	require.Equal(t, "tenant-a", info.SandboxNamespace)
	require.Equal(t, "stateless-sb", info.SandboxName)
	require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", info.SandboxUID)

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "malformed-sb", Port: 8080})
	require.ErrorIs(t, err, ErrResolutionUnavailable)

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "no-uid-sb", Port: 8080})
	require.ErrorIs(t, err, ErrResolutionUnavailable)
}
