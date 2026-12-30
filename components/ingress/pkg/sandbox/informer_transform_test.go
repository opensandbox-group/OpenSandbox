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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	fakeclientset "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/client/clientset/versioned/fake"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/utils"
)

func TestTrimBatchSandboxForIngress(t *testing.T) {
	orig := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "sb-1",
			Namespace:       "tenant-a",
			UID:             types.UID("uid-123"),
			ResourceVersion: "77",
			Finalizers:      []string{"sandbox.opensandbox.io/finalizer"},
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "controller", Operation: metav1.ManagedFieldsOperationApply},
			},
			Labels: map[string]string{
				"app": "sandbox",
			},
			Annotations: map[string]string{
				utils.AnnotationEndpoints:                   `["10.0.0.1"]`,
				AnnotationSecureAccess:                      "v1:a",
				AnnotationAccessToken:                       "legacy-tok",
				"kubectl.kubernetes.io/last-applied-config": "large-json-payload",
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "ubuntu:latest"},
					},
				},
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas:           1,
			Allocated:          1,
			Ready:              1,
			ObservedGeneration: 3,
		},
	}

	got, err := trimBatchSandboxForIngress(orig)
	require.NoError(t, err)
	trimmed, ok := got.(*sandboxv1alpha1.BatchSandbox)
	require.True(t, ok)
	assert.NotSame(t, orig, trimmed)

	assert.Equal(t, "sb-1", trimmed.Name)
	assert.Equal(t, "tenant-a", trimmed.Namespace)
	assert.Equal(t, types.UID("uid-123"), trimmed.UID)
	assert.Equal(t, "77", trimmed.ResourceVersion)
	assert.Equal(t, int32(1), trimmed.Status.Ready)
	assert.Equal(t, int32(1), trimmed.Status.Replicas)
	assert.Equal(t, map[string]string{
		utils.AnnotationEndpoints: `["10.0.0.1"]`,
		AnnotationSecureAccess:    "v1:a",
		AnnotationAccessToken:     "legacy-tok",
	}, trimmed.Annotations)

	// Heavy fields must be stripped.
	assert.Nil(t, trimmed.Spec.Template)
	assert.Nil(t, trimmed.Spec.Replicas)
	assert.Empty(t, trimmed.ManagedFields)
	assert.Empty(t, trimmed.Finalizers)
	assert.Nil(t, trimmed.Labels)
	assert.Zero(t, trimmed.Status.Allocated)
	assert.Zero(t, trimmed.Status.ObservedGeneration)

	// Mutating original map does not affect trimmed object.
	orig.Annotations[utils.AnnotationEndpoints] = "mutated"
	assert.Equal(t, `["10.0.0.1"]`, trimmed.Annotations[utils.AnnotationEndpoints])

	// Idempotent across repeated calls.
	gotAgain, err := trimBatchSandboxForIngress(trimmed)
	require.NoError(t, err)
	assert.Equal(t, trimmed, gotAgain)

	// Tombstone passes through untouched.
	tombstone := cache.DeletedFinalStateUnknown{Key: "tenant-a/sb-1", Obj: trimmed}
	gotTombstone, err := trimBatchSandboxForIngress(tombstone)
	require.NoError(t, err)
	assert.Equal(t, tombstone, gotTombstone)

	// Object without retained annotations yields nil map.
	noRetained := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sb-plain",
			Namespace:   "tenant-a",
			Annotations: map[string]string{"unrelated": "drop"},
		},
	}
	gotPlain, err := trimBatchSandboxForIngress(noRetained)
	require.NoError(t, err)
	assert.Nil(t, gotPlain.(*sandboxv1alpha1.BatchSandbox).Annotations)
}

func TestBatchSandboxProvider_InformerTransformEndToEnd(t *testing.T) {
	sb := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "e2e-sb",
			Namespace:       "tenant-a",
			UID:             types.UID("uid-e2e"),
			ResourceVersion: "1",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "controller"},
			},
			Labels: map[string]string{"drop": "me"},
			Annotations: map[string]string{
				utils.AnnotationEndpoints: `["10.1.0.5"]`,
				AnnotationSecureAccess:    "v1:a",
				"unrelated":               "heavy",
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr(int32(1)),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "sandbox", Image: "img:v1"}},
				},
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Replicas: 1,
			Ready:    1,
		},
	}

	fakeClient := fakeclientset.NewSimpleClientset()
	_, err := fakeClient.SandboxV1alpha1().BatchSandboxes("tenant-a").Create(context.Background(), sb, metav1.CreateOptions{})
	require.NoError(t, err)
	provider, err := newBatchSandboxProviderWithClient(fakeClient, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, provider.Start(ctx))

	cached, exists, err := provider.informer.GetStore().GetByKey("tenant-a/e2e-sb")
	require.NoError(t, err)
	require.True(t, exists)
	trimmed := cached.(*sandboxv1alpha1.BatchSandbox)
	assert.Nil(t, trimmed.Spec.Template)
	assert.Empty(t, trimmed.ManagedFields)
	assert.Nil(t, trimmed.Labels)
	assert.Equal(t, map[string]string{
		utils.AnnotationEndpoints: `["10.1.0.5"]`,
		AnnotationSecureAccess:    "v1:a",
	}, trimmed.Annotations)

	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "e2e-sb", Port: 8080})
	require.NoError(t, err)
	assert.Equal(t, "10.1.0.5", info.Endpoint)
	assert.True(t, info.SecureAccessRequired)
	assert.Equal(t, "a", info.SecureAccessKeyID)
	assert.Equal(t, "tenant-a", info.SandboxNamespace)
	assert.Equal(t, "e2e-sb", info.SandboxName)
	assert.Equal(t, "uid-e2e", info.SandboxUID)

	// Update and delete events propagate cleanly through the transformed informer cache.
	updated := sb.DeepCopy()
	updated.ResourceVersion = "2"
	updated.Annotations[utils.AnnotationEndpoints] = `["10.1.0.9"]`
	_, err = fakeClient.SandboxV1alpha1().BatchSandboxes("tenant-a").Update(ctx, updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		gotInfo, resolveErr := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "e2e-sb", Port: 8080})
		return resolveErr == nil && gotInfo.Endpoint == "10.1.0.9"
	}, 2*time.Second, 20*time.Millisecond)

	err = fakeClient.SandboxV1alpha1().BatchSandboxes("tenant-a").Delete(ctx, "e2e-sb", metav1.DeleteOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, resolveErr := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "e2e-sb", Port: 8080})
		return errors.Is(resolveErr, ErrSandboxNotFound)
	}, 2*time.Second, 20*time.Millisecond)
}

func TestTrimAgentSandboxForIngress(t *testing.T) {
	raw := buildUnstructuredSandbox("sandbox-demo", "tenant-a")
	raw.SetUID("agent-uid-1")
	raw.SetResourceVersion("12")
	raw.SetLabels(map[string]string{"drop": "label"})
	raw.SetAnnotations(map[string]string{
		AnnotationSecureAccess: "v1:k",
		AnnotationAccessToken:  "legacy-secret",
		"unrelated":            "drop-me",
	})
	raw.Object["metadata"].(map[string]any)["managedFields"] = []any{
		map[string]any{"manager": "agent-controller"},
	}
	raw.Object["status"] = map[string]any{
		"serviceFQDN": "sandbox-demo.tenant-a.svc.cluster.local",
		"conditions": []any{
			map[string]any{"type": "Other", "status": "True"},
			map[string]any{"type": "Ready", "status": "True"},
		},
	}

	got, err := trimAgentSandboxForIngress(raw)
	require.NoError(t, err)
	slim, ok := got.(*slimAgentSandbox)
	require.True(t, ok)

	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(slim)
	require.NoError(t, err)
	assert.Equal(t, "tenant-a/sandbox-demo", key)

	assert.Equal(t, "sandbox-demo", slim.GetName())
	assert.Equal(t, "tenant-a", slim.GetNamespace())
	assert.Equal(t, types.UID("agent-uid-1"), slim.GetUID())
	assert.Equal(t, "12", slim.GetResourceVersion())
	assert.Nil(t, slim.GetLabels())
	assert.Equal(t, map[string]string{
		AnnotationSecureAccess: "v1:k",
		AnnotationAccessToken:  "legacy-secret",
	}, slim.GetAnnotations())
	assert.True(t, slim.hasStatus)
	assert.True(t, slim.ready)
	assert.Equal(t, "sandbox-demo.tenant-a.svc.cluster.local", slim.serviceFQDN)

	// Idempotent on already-trimmed *slimAgentSandbox.
	gotAgain, err := trimAgentSandboxForIngress(slim)
	require.NoError(t, err)
	assert.Same(t, slim, gotAgain)

	// Tombstone passes through untouched.
	tombstone := cache.DeletedFinalStateUnknown{Key: "tenant-a/sandbox-demo", Obj: slim}
	gotTombstone, err := trimAgentSandboxForIngress(tombstone)
	require.NoError(t, err)
	assert.Equal(t, tombstone, gotTombstone)
}

func TestAgentSandboxProvider_InformerTransformEndToEnd(t *testing.T) {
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

	readyObj := buildUnstructuredSandbox("demo", "tenant-a")
	readyObj.SetUID("uid-agent-ready")
	readyObj.SetResourceVersion("1")
	readyObj.SetAnnotations(map[string]string{
		AnnotationSecureAccess: "v1:a",
		"drop-me":              "large",
	})
	readyObj.Object["status"] = map[string]any{
		"serviceFQDN": "demo.tenant-a.svc.cluster.local",
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "True"},
		},
	}

	notReadyObj := buildUnstructuredSandbox("pending", "tenant-a")
	notReadyObj.SetResourceVersion("1")
	notReadyObj.Object["status"] = map[string]any{
		"serviceFQDN": "pending.tenant-a.svc.cluster.local",
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "Booting", "message": "starting"},
		},
	}

	require.NoError(t, fakeDyn.Tracker().Create(gvr, readyObj, "tenant-a"))
	require.NoError(t, fakeDyn.Tracker().Create(gvr, notReadyObj, "tenant-a"))

	provider, err := newAgentSandboxProviderWithClient(fakeDyn, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, provider.Start(ctx))

	// Cache must hold *slimAgentSandbox instead of *unstructured.Unstructured.
	stored, exists, err := provider.informer.GetStore().GetByKey("tenant-a/demo")
	require.NoError(t, err)
	require.True(t, exists)
	slim, ok := stored.(*slimAgentSandbox)
	require.True(t, ok, "expected *slimAgentSandbox in cache, got %T", stored)
	assert.Equal(t, map[string]string{AnnotationSecureAccess: "v1:a"}, slim.GetAnnotations())

	info, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "demo", Port: 8080})
	require.NoError(t, err)
	assert.Equal(t, "demo.tenant-a.svc.cluster.local", info.Endpoint)
	assert.True(t, info.SecureAccessRequired)
	assert.Equal(t, "a", info.SecureAccessKeyID)
	assert.Equal(t, "uid-agent-ready", info.SandboxUID)

	_, err = provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "pending", Port: 8080})
	require.ErrorIs(t, err, ErrSandboxNotReady)
	assert.Contains(t, err.Error(), "Booting: starting")

	// Update and delete propagate cleanly through the transformed dynamic informer.
	updatedObj := readyObj.DeepCopy()
	updatedObj.SetResourceVersion("2")
	updatedObj.Object["status"].(map[string]any)["serviceFQDN"] = "demo-v2.tenant-a.svc.cluster.local"
	_, err = fakeDyn.Resource(gvr).Namespace("tenant-a").Update(ctx, updatedObj, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		gotInfo, resolveErr := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "demo", Port: 8080})
		return resolveErr == nil && gotInfo.Endpoint == "demo-v2.tenant-a.svc.cluster.local"
	}, 2*time.Second, 20*time.Millisecond)

	err = fakeDyn.Resource(gvr).Namespace("tenant-a").Delete(ctx, "demo", metav1.DeleteOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, resolveErr := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "demo", Port: 8080})
		return errors.Is(resolveErr, ErrSandboxNotFound)
	}, 2*time.Second, 20*time.Millisecond)
}
