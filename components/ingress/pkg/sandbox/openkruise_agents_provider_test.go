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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func TestKruiseResolvesCurrentPod(t *testing.T) {
	ready := []any{map[string]any{"type": "Ready", "status": "True"}}
	sbx := &unstructured.Unstructured{Object: map[string]any{
		// A renewal updates shutdownTime before the controller observes the new generation.
		"metadata": map[string]any{
			"name": "public-id", "namespace": "sandbox", "uid": "sandbox-uid", "generation": int64(2),
		},
		"spec": map[string]any{"shutdownTime": time.Now().Add(time.Hour).Format(time.RFC3339Nano)},
		"status": map[string]any{
			"observedGeneration": int64(1),
			"phase":              "Running",
			"conditions":         ready,
			"podInfo":            map[string]any{"podUID": "pod-uid", "podIP": "10.0.0.2"},
		},
	}}
	sbx.SetLabels(map[string]string{kruiseSandboxID: "public-id"})
	sbx.SetAnnotations(map[string]string{AnnotationAccessToken: "access-token"})
	pod := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "public-id", "namespace": "sandbox", "uid": "stale-pod-uid",
			"ownerReferences": []any{map[string]any{"uid": "sandbox-uid", "controller": true}},
		},
		"status": map[string]any{"conditions": ready, "podIP": "10.0.0.2"},
	}}
	sbx.SetGroupVersionKind(kruiseSandboxResource.GroupVersion().WithKind("Sandbox"))
	pod.SetGroupVersionKind(podResource.GroupVersion().WithKind("Pod"))
	pod.SetLabels(map[string]string{kruiseSandboxID: "public-id"})
	unrelated := pod.DeepCopy()
	unrelated.SetName("unrelated")
	unrelated.SetLabels(nil)
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		kruiseSandboxResource: "SandboxList", podResource: "PodList",
	}, pod, unrelated)
	// The fake tracker guesses "sandboxs" from the kind unless given the resource.
	if err := client.Tracker().Create(kruiseSandboxResource, sbx, sbx.GetNamespace()); err != nil {
		t.Fatal(err)
	}
	provider, err := newOpenKruiseAgentsProviderWithClient(client, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := provider.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := provider.pods.GetStore().ListKeys(); len(got) != 1 || got[0] != "sandbox/public-id" {
		t.Fatalf("unexpected Pod cache: %v", got)
	}
	target := EndpointTarget{SandboxID: "public-id", Port: 8080}
	if _, err := provider.ResolveEndpoint(ctx, target); !errors.Is(err, ErrSandboxNotReady) {
		t.Fatalf("stale Pod resolved: %v", err)
	}
	pod = pod.DeepCopy()
	pod.SetUID("pod-uid")
	if err := provider.pods.GetStore().Update(pod); err != nil {
		t.Fatal(err)
	}
	endpoint, err := provider.ResolveEndpoint(ctx, target)
	if err != nil || endpoint.Endpoint != "10.0.0.2" || endpoint.SecureAccessToken != "access-token" {
		t.Fatalf("Kruise route = %+v, %v", endpoint, err)
	}

	if _, err := provider.ResolveEndpoint(ctx, EndpointTarget{SandboxID: "public-id", Namespace: "other"}); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("cross-namespace lookup: %v", err)
	}
	sbx = sbx.DeepCopy()
	info := map[string]any{"podUID": "replacement-uid", "podIP": "10.0.0.3"}
	if err := unstructured.SetNestedMap(sbx.Object, info, "status", "podInfo"); err != nil {
		t.Fatal(err)
	}
	if err := provider.sandboxes.GetStore().Update(sbx); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ResolveEndpoint(ctx, target); !errors.Is(err, ErrSandboxNotReady) {
		t.Fatalf("resolved old Pod while replacing: %v", err)
	}
	replacement := pod.DeepCopy()
	replacement.SetUID("replacement-uid")
	replacement.Object["status"] = map[string]any{"conditions": ready, "podIP": "10.0.0.3"}
	if err := provider.pods.GetStore().Update(replacement); err != nil {
		t.Fatal(err)
	}
	endpoint, err = provider.ResolveEndpoint(ctx, target)
	if err != nil || endpoint.Endpoint != "10.0.0.3" {
		t.Fatalf("replacement route = %+v, %v", endpoint, err)
	}

	duplicate := sbx.DeepCopy()
	duplicate.SetNamespace("other")
	if err := provider.sandboxes.GetStore().Add(duplicate); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ResolveEndpoint(ctx, target); err == nil {
		t.Fatal("ambiguous ID resolved without a namespace")
	}
	target.Namespace = "sandbox"
	expired := sbx.DeepCopy()
	expired.Object["spec"] = map[string]any{"shutdownTime": "2020-01-01T00:00:00Z"}
	if err := provider.sandboxes.GetStore().Update(expired); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ResolveEndpoint(ctx, target); !errors.Is(err, ErrSandboxNotReady) {
		t.Fatalf("expired sandbox resolved: %v", err)
	}
}
