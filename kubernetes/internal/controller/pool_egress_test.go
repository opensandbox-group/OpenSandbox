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

package controller

import (
	"context"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"net"
	"net/http"
	"net/http/httptest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPoolEgressMissingBindingBlocksTasks(t *testing.T) {
	r := &BatchSandboxReconciler{}
	claim := &sandboxv1alpha1.BatchSandbox{}
	claim.Spec.PoolRef = "pool"
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Env: []corev1.EnvVar{{Name: "OPENSANDBOX_EGRESS_POOL", Value: "true"}}}}}}
	view := runtimeView{status: &sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseSucceed, Ready: 1}, endpointIPs: []string{"192.0.2.1"}}
	if _, err := r.reconcileTasks(context.Background(), claim, []*corev1.Pod{pod}, &view); err == nil || err.Error() != "pool requires a per-claim network policy" {
		t.Fatal("task scheduling did not enforce policy binding first")
	}
	if view.status.Phase != sandboxv1alpha1.BatchSandboxPhasePending || view.status.Ready != 0 || len(view.endpointIPs) != 0 {
		t.Fatalf("failed claim published readiness: %+v", view)
	}
	claim.Spec.PoolRef = ""
	claim.ObjectMeta = metav1.ObjectMeta{UID: "claim", Annotations: map[string]string{claimPolicyAnnotation: `{"defaultAction":"deny"}`}}
	if err := r.bindPoolEgress(context.Background(), claim, []*corev1.Pod{pod}); err == nil {
		t.Fatal("missing token accepted")
	}
}

func TestPoolClaimTransportNoRedirect(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("OPENSANDBOX-EGRESS-AUTH") != "secret" || r.Method != http.MethodPut {
			t.Error("missing authenticated PUT")
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	if _, err := putPoolClaim(context.Background(), server.URL, "secret", []byte(`{}`)); err == nil || calls != 1 {
		t.Fatal("redirect followed")
	}
}

func TestPoolEgressLifecycleConstraints(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := sandboxv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, strategy := range []sandboxv1alpha1.RecycleType{sandboxv1alpha1.RecycleTypeNoop, sandboxv1alpha1.RecycleTypeRestart, sandboxv1alpha1.RecycleTypeDelete} {
		t.Run(string(strategy), func(t *testing.T) {
			pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test"}}
			pool.Spec.RecycleStrategy = &sandboxv1alpha1.RecycleStrategy{Type: strategy}
			r := &BatchSandboxReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pool).Build()}
			claim := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{UID: "claim", Namespace: "test", Annotations: map[string]string{
				claimPolicyAnnotation: `{"defaultAction":"deny"}`, claimTokenAnnotation: strings.Repeat("a", 64),
			}}}
			claim.Spec.PoolRef = "pool"
			pod := &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways}}
			err := r.bindPoolEgress(context.Background(), claim, []*corev1.Pod{pod})
			expected := "pool egress requires delete-on-release"
			if strategy == sandboxv1alpha1.RecycleTypeDelete {
				expected = "pool egress requires non-restarting pods"
			}
			if err == nil || err.Error() != expected {
				t.Fatalf("unsafe lifecycle accepted: %v", err)
			}
		})
	}
}

func TestDetachedPoolClaimRetriesBeforePublishingReady(t *testing.T) {
	ctx := context.Background()
	claimToken, bootstrap := strings.Repeat("a", 64), strings.Repeat("b", 64)
	attempts := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		token := req.Header.Get("OpenSandbox-Egress-Auth")
		attempts <- token
		if req.URL.Path != "/claim" || req.Method != http.MethodPut {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		if token == claimToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if len(attempts) == 4 && token == bootstrap {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = original }()
	claim := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "test", UID: "claim", Annotations: map[string]string{claimPolicyAnnotation: `{"defaultAction":"deny"}`, claimTokenAnnotation: claimToken}}}
	claim.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseResuming
	pod := &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Env: []corev1.EnvVar{{Name: "OPENSANDBOX_EGRESS_POOL", Value: "true"}, {Name: "OPENSANDBOX_EGRESS_TOKEN", Value: bootstrap}}}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	r := newTestReconciler(claim)
	pods := []*corev1.Pod{pod}
	var current sandboxv1alpha1.BatchSandbox
	key := client.ObjectKeyFromObject(claim)
	require.NoError(t, r.Get(ctx, key, &current))
	view := buildRuntimeView(&current, pods)
	_, err := r.reconcileTasks(ctx, &current, pods, &view)
	require.Error(t, err)
	_, errs := r.persistRuntimeView(ctx, &current, view)
	require.Empty(t, errs)
	require.NoError(t, r.Get(ctx, key, &current))
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseResuming, current.Status.Phase)
	require.Zero(t, current.Status.Ready)
	require.NoError(t, r.bindPoolEgress(ctx, &current, pods))
	require.Len(t, attempts, 4)
	for _, want := range []string{claimToken, bootstrap, claimToken, bootstrap} {
		require.Equal(t, want, <-attempts)
	}
	view = buildRuntimeView(&current, pods)
	_, errs = r.persistRuntimeView(ctx, &current, view)
	require.Empty(t, errs)
	require.NoError(t, r.Get(ctx, key, &current))
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, current.Status.Phase)
}
