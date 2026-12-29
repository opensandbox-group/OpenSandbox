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
	"errors"
	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/noderuntime"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"strings"
	"testing"
	"time"
)

func heartbeatRestoreFixture(t *testing.T) (*KubernetesRestoreExecutor, *sandboxv1alpha1.BatchSandbox, client.WithWatch, *time.Time) {
	t.Helper()
	bs, snap, scheme := restoreExecutorObjects(t, nil)
	require.NoError(t, coordinationv1.AddToScheme(scheme))
	require.NoError(t, nodev1.AddToScheme(scheme))
	now := time.Now().UTC().Truncate(time.Second)
	class := *bs.Spec.Template.Spec.RuntimeClassName
	fp := &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: class, RuntimeHandler: class, RuntimeType: "io.containerd.kata.v2", RuntimePath: "/opt/kata/bin/shim", RuntimeConfigPath: "/opt/kata/config.toml", RuntimeSnapshotter: "devmapper", RuntimeSandboxer: "podsandbox", ContainerdNamespace: "k8s.io", KataCommit: "test-kata", ContainerdVersion: "2.2.0", FirecrackerVersion: "1.12.0"}
	digest := "sha256:" + strings.Repeat("a", 64)
	fp.KataPatchSetDigest, fp.GuestKernelDigest, fp.GuestRootfsDigest, fp.KataAgentDigest, fp.RuntimeConfigDigest, fp.CPUFeatureSet = digest, digest, digest, digest, digest, digest
	snap.Status.RuntimeFingerprint = fp
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-221", UID: "node-uid", Labels: map[string]string{"opensandbox.io/runtime": "kata-firecracker", "kubernetes.io/hostname": "node-221"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	owner := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-agent", Namespace: noderuntime.DefaultNamespace, UID: "reporter-uid"}, Spec: corev1.PodSpec{NodeName: node.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1.Pod{}, node).WithObjects(bs, snap, node, owner, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: class}, Handler: class}).Build()
	reporter := &noderuntime.Reporter{Client: c, APIReader: c, Namespace: owner.Namespace, PodName: owner.Name, PodUID: string(owner.UID), NodeName: node.Name, Now: func() time.Time { return now }, Measure: func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error) { return fp.DeepCopy(), nil }}
	require.NoError(t, reporter.Publish(context.Background(), class))
	return &KubernetesRestoreExecutor{Client: c, APIReader: c, Now: func() time.Time { return now }, HealthProbe: func(context.Context, *corev1.Pod) error { return nil }}, bs, c, &now
}
func deleteHeartbeat(t *testing.T, c client.Client) {
	t.Helper()
	leases := &coordinationv1.LeaseList{}
	require.NoError(t, c.List(context.Background(), leases))
	require.Len(t, leases.Items, 1)
	require.NoError(t, c.Delete(context.Background(), &leases.Items[0]))
}
func assertNoRestorePod(t *testing.T, c client.Client, bs *sandboxv1alpha1.BatchSandbox) {
	t.Helper()
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, &corev1.Pod{})))
}
func restoreHeartbeatPod(t *testing.T, c client.Client, bs *sandboxv1alpha1.BatchSandbox) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
	return pod
}
func readyHeartbeatPod(t *testing.T, c client.Client, bs *sandboxv1alpha1.BatchSandbox) {
	t.Helper()
	pod := restoreHeartbeatPod(t, c, bs)
	pod.UID = "restore-pod-uid"
	pod.Spec.NodeName = "node-221"
	require.NoError(t, c.Update(context.Background(), pod))
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.250.0.42", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	require.NoError(t, c.Status().Update(context.Background(), pod))
}
func TestRestoreRuntimeHeartbeatDefaultGateBeforeCreation(t *testing.T) {
	for _, mode := range []string{"missing", "expired", "fingerprint", "api-denied"} {
		t.Run(mode, func(t *testing.T) {
			e, bs, c, now := heartbeatRestoreFixture(t)
			switch mode {
			case "missing":
				deleteHeartbeat(t, c)
			case "expired":
				*now = now.Add(noderuntime.TTL)
			case "fingerprint":
				snap := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: bs.Spec.RestoreFromSnapshot}, snap))
				snap.Status.RuntimeFingerprint.GuestRootfsDigest = "sha256:" + strings.Repeat("b", 64)
				require.NoError(t, c.Update(context.Background(), snap))
			case "api-denied":
				e.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*coordinationv1.Lease); ok {
						return apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, key.Name, errors.New("denied"))
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			phase, reason, err := e.Execute(context.Background(), bs)
			if mode == "api-denied" {
				require.True(t, apierrors.IsForbidden(err))
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
				require.Empty(t, reason)
			} else {
				require.NoError(t, err)
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
				require.Equal(t, ReasonRuntimeIncompatible, reason)
			}
			assertNoRestorePod(t, c, bs)
		})
	}
}
func TestRestoreRuntimeHeartbeatValidRecordPermitsGatedLifecycle(t *testing.T) {
	e, bs, c, _ := heartbeatRestoreFixture(t)
	e.Client = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		switch obj.(type) {
		case *coordinationv1.Lease, *corev1.Node:
			return errors.New("cached evidence reader used")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	phase, reason, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	require.True(t, hasRestoreSchedulingGate(restoreHeartbeatPod(t, c, bs)))
	_, reason, err = e.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.False(t, hasRestoreSchedulingGate(restoreHeartbeatPod(t, c, bs)))
	readyHeartbeatPod(t, c, bs)
	phase, reason, err = e.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, phase)
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.Equal(t, "[\"10.250.0.42\"]", current.Annotations[annotationSandboxEndpoints])
}
func TestRestoreRuntimeHeartbeatLossDuringActivationKeepsGate(t *testing.T) {
	e, bs, c, _ := heartbeatRestoreFixture(t)
	_, _, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	reads := 0
	e.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok {
			reads++
			if reads == 2 {
				deleteHeartbeat(t, c)
			}
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	phase, reason, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
	require.Equal(t, ReasonRuntimeIncompatible, reason)
	require.True(t, hasRestoreSchedulingGate(restoreHeartbeatPod(t, c, bs)))
}
func TestRestoreRuntimeHeartbeatLossDuringHealthCannotPublish(t *testing.T) {
	e, bs, c, _ := heartbeatRestoreFixture(t)
	_, _, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	_, _, err = e.Execute(context.Background(), bs)
	require.NoError(t, err)
	readyHeartbeatPod(t, c, bs)
	e.HealthProbe = func(context.Context, *corev1.Pod) error { deleteHeartbeat(t, c); return nil }
	phase, reason, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
	require.Equal(t, ReasonRuntimeIncompatible, reason)
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.Empty(t, current.Annotations[annotationSandboxEndpoints])
}
