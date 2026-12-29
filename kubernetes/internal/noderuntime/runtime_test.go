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

package noderuntime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func runtimeFixture(t *testing.T) (*Reporter, Reader, *sandboxv1alpha1.RuntimeFingerprint, client.WithWatch, time.Time) {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, nodev1.AddToScheme(s))
	require.NoError(t, coordinationv1.AddToScheme(s))
	now := time.Now().UTC().Truncate(time.Second)
	fp := &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: "kata-canary", RuntimeHandler: "kata-canary", RuntimeType: "io.containerd.kata.v2", RuntimePath: "/opt/kata/bin/shim", RuntimeConfigPath: "/opt/kata/config.toml", RuntimeSnapshotter: "devmapper", RuntimeSandboxer: "podsandbox", ContainerdNamespace: "k8s.io", KataCommit: "test-kata", ContainerdVersion: "2.2.0", FirecrackerVersion: "1.12.0"}
	digest := "sha256:" + strings.Repeat("a", 64)
	fp.KataPatchSetDigest, fp.GuestKernelDigest, fp.GuestRootfsDigest, fp.KataAgentDigest, fp.RuntimeConfigDigest, fp.CPUFeatureSet = digest, digest, digest, digest, digest, digest
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-221", UID: "node-uid", Labels: map[string]string{"opensandbox.io/runtime": "kata-firecracker", "kubernetes.io/hostname": "node-221"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "agent-a", Namespace: "runtime-system", UID: "agent-uid"}, Spec: corev1.PodSpec{NodeName: node.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(pod, node).WithObjects(node, pod, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: fp.RuntimeClassName}, Handler: fp.RuntimeHandler}).Build()
	r := &Reporter{Client: c, APIReader: c, Namespace: pod.Namespace, PodName: pod.Name, PodUID: string(pod.UID), NodeName: node.Name, RuntimeClasses: []string{fp.RuntimeClassName}, Now: func() time.Time { return now }, Measure: func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error) { return fp.DeepCopy(), nil }}
	return r, Reader{APIReader: c, Namespace: pod.Namespace}, fp, c, now
}

func fixtureLease(t *testing.T, c client.Client) *coordinationv1.Lease {
	t.Helper()
	list := &coordinationv1.LeaseList{}
	require.NoError(t, c.List(context.Background(), list))
	require.Len(t, list.Items, 1)
	return list.Items[0].DeepCopy()
}

func TestNodeRuntimePublishesMeasuredLeaseAndVerifiesWholeFingerprint(t *testing.T) {
	r, reader, fp, c, now := runtimeFixture(t)
	require.NoError(t, r.Publish(context.Background(), fp.RuntimeClassName))
	lease := fixtureLease(t, c)
	require.Equal(t, "agent-uid", *lease.Spec.HolderIdentity)
	require.Equal(t, int32(300), *lease.Spec.LeaseDurationSeconds)
	require.Equal(t, "agent-uid", string(lease.OwnerReferences[0].UID))
	require.True(t, lease.Spec.RenewTime.Time.Equal(now))
	require.NoError(t, reader.Verify(context.Background(), "node-221", fp, now.Add(299*time.Second)))
	changed := fp.DeepCopy()
	changed.GuestRootfsDigest = "sha256:" + strings.Repeat("b", 64)
	require.ErrorIs(t, reader.Verify(context.Background(), "node-221", changed, now), ErrIncompatible)
	// Heartbeats never create a workload or mutate the existing reporter Pod.
	pods := &corev1.PodList{}
	require.NoError(t, c.List(context.Background(), pods))
	require.Len(t, pods.Items, 1)
	require.Empty(t, pods.Items[0].Finalizers)
}

func TestNodeRuntimeRejectsStaleFutureAndReplacedEvidence(t *testing.T) {
	for _, mode := range []string{"expired", "future", "node-uid", "node-not-ready", "node-unschedulable", "pool", "hostname", "pod-uid", "pod-node", "pod-terminating", "handler", "lease-owner", "lease-duration", "hash", "invalid-json", "missing-lease", "missing-node"} {
		t.Run(mode, func(t *testing.T) {
			r, reader, fp, c, now := runtimeFixture(t)
			ctx := context.Background()
			require.NoError(t, r.Publish(ctx, fp.RuntimeClassName))
			lease := fixtureLease(t, c)
			switch mode {
			case "expired":
				now = now.Add(5 * time.Minute)
			case "future":
				now = now.Add(-time.Microsecond)
			case "node-uid", "node-not-ready", "node-unschedulable", "pool", "hostname", "missing-node":
				node := &corev1.Node{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "node-221"}, node))
				switch mode {
				case "node-uid":
					node.UID = "replacement-node"
				case "node-not-ready":
					node.Status.Conditions[0].Status = corev1.ConditionFalse
					require.NoError(t, c.Status().Update(ctx, node))
				case "node-unschedulable":
					node.Spec.Unschedulable = true
				case "pool":
					delete(node.Labels, "opensandbox.io/runtime")
				case "hostname":
					node.Labels["kubernetes.io/hostname"] = "another-node"
				case "missing-node":
					require.NoError(t, c.Delete(ctx, node))
				}
				if mode != "missing-node" {
					require.NoError(t, c.Update(ctx, node))
				}
			case "pod-uid", "pod-node", "pod-terminating":
				pod := &corev1.Pod{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: r.PodName}, pod))
				if mode == "pod-uid" {
					pod.UID = "replacement-pod"
				} else if mode == "pod-node" {
					pod.Spec.NodeName = "another-node"
				} else {
					pod.Finalizers = []string{"test/hold"}
				}
				require.NoError(t, c.Update(ctx, pod))
				if mode == "pod-terminating" {
					require.NoError(t, c.Delete(ctx, pod))
				}
			case "handler":
				class := &nodev1.RuntimeClass{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Name: fp.RuntimeClassName}, class))
				class.Handler = "other-handler"
				require.NoError(t, c.Update(ctx, class))
			case "lease-owner":
				lease.OwnerReferences[0].UID = "foreign-owner"
			case "lease-duration":
				*lease.Spec.LeaseDurationSeconds = 900
			case "hash":
				lease.Annotations[FingerprintDigestAnnotation] = "forged"
			case "invalid-json":
				lease.Annotations[RecordAnnotation] = "{}"
			case "missing-lease":
				require.NoError(t, c.Delete(ctx, lease))
			}
			if strings.HasPrefix(mode, "lease-") || mode == "hash" || mode == "invalid-json" {
				require.NoError(t, c.Update(ctx, lease))
			}
			require.ErrorIs(t, reader.Verify(ctx, "node-221", fp, now), ErrIncompatible)
		})
	}
}

func TestNodeRuntimeMeasurementFailureCannotRenewOrDeleteForeignLease(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "owned", true: "foreign"}[foreign], func(t *testing.T) {
			r, _, fp, c, _ := runtimeFixture(t)
			ctx := context.Background()
			require.NoError(t, r.Publish(ctx, fp.RuntimeClassName))
			if foreign {
				lease := fixtureLease(t, c)
				*lease.Spec.HolderIdentity = "foreign"
				require.NoError(t, c.Update(ctx, lease))
			}
			r.Measure = func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error) {
				return nil, errors.New("measurement failed")
			}
			require.Error(t, r.Publish(ctx, fp.RuntimeClassName))
			leases := &coordinationv1.LeaseList{}
			require.NoError(t, c.List(ctx, leases))
			if foreign {
				require.Len(t, leases.Items, 1)
				require.Equal(t, "foreign", *leases.Items[0].Spec.HolderIdentity)
			} else {
				require.Empty(t, leases.Items)
			}
		})
	}
}

func TestNodeRuntimeReadFailuresDoNotBecomeCompatibilityEvidence(t *testing.T) {
	r, reader, fp, c, now := runtimeFixture(t)
	require.NoError(t, r.Publish(context.Background(), fp.RuntimeClassName))
	denied := apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "runtime-info", errors.New("denied"))
	reader.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*coordinationv1.Lease); ok {
			return denied
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	err := reader.Verify(context.Background(), "node-221", fp, now)
	require.True(t, apierrors.IsForbidden(err))
	require.NotErrorIs(t, err, ErrIncompatible, "an uncertain read was turned into an authoritative mismatch")
}

func TestNodeRuntimeOwnershipAndMeasurementAreRecheckedBeforeWrite(t *testing.T) {
	for _, mode := range []string{"old-live-owner", "old-owner-gone", "late-pod-replacement", "slow-measurement", "invalid-fingerprint", "conflict"} {
		t.Run(mode, func(t *testing.T) {
			r, _, fp, c, now := runtimeFixture(t)
			ctx := context.Background()
			require.NoError(t, r.Publish(ctx, fp.RuntimeClassName))
			before := fixtureLease(t, c)
			if strings.HasPrefix(mode, "old-") {
				if mode == "old-owner-gone" {
					old := &corev1.Pod{}
					require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: r.PodName}, old))
					require.NoError(t, c.Delete(ctx, old))
				}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: "agent-b", UID: "agent-b-uid"}, Spec: corev1.PodSpec{NodeName: r.NodeName}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
				require.NoError(t, c.Create(ctx, pod))
				r.PodName, r.PodUID = pod.Name, string(pod.UID)
			} else if mode == "conflict" {
				r.Client = interceptor.NewClient(c, interceptor.Funcs{Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					return apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, before.Name, errors.New("conflict"))
				}})
			} else {
				r.Measure = func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error) {
					if mode == "late-pod-replacement" {
						pod := &corev1.Pod{}
						require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: r.PodName}, pod))
						pod.UID = "late-pod"
						require.NoError(t, c.Update(ctx, pod))
					}
					if mode == "slow-measurement" {
						r.Now = func() time.Time { return now.Add(5 * time.Minute) }
					}
					got := fp.DeepCopy()
					if mode == "invalid-fingerprint" {
						got.CPUFeatureSet = "declared-pool"
					}
					return got, nil
				}
			}
			err := r.Publish(ctx, fp.RuntimeClassName)
			if mode == "old-owner-gone" {
				require.NoError(t, err)
				require.Equal(t, "agent-b-uid", *fixtureLease(t, c).Spec.HolderIdentity)
			} else {
				require.Error(t, err)
			}
			if mode == "old-live-owner" || mode == "conflict" {
				require.Equal(t, before, fixtureLease(t, c))
			}
		})
	}
}
