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
	"os"
	"path/filepath"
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
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// This starts a private API server and etcd, never an existing cluster. Runtime
// measurement is a typed test input; no Guest or actual reporter Pod is started.
func TestNodeRuntimeEnvtestLeaseOwnershipAndFreshness(t *testing.T) {
	assets := os.Getenv("OSB_TEST_NODE_RUNTIME_ENVTEST_ASSETS")
	if assets == "" {
		t.Skip("set OSB_TEST_NODE_RUNTIME_ENVTEST_ASSETS to an isolated envtest binary directory")
	}
	require.True(t, filepath.IsAbs(assets))
	plane := &envtest.Environment{UseExistingCluster: ptr.To(false), BinaryAssetsDirectory: assets}
	cfg, err := plane.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plane.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nodev1.AddToScheme(scheme))
	require.NoError(t, coordinationv1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "runtime-info-canary"}}
	require.NoError(t, c.Create(ctx, ns))
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-canary", Labels: map[string]string{"opensandbox.io/runtime": "kata-firecracker", "kubernetes.io/hostname": "node-canary"}}}
	require.NoError(t, c.Create(ctx, node))
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	require.NoError(t, c.Status().Update(ctx, node))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reporter", Namespace: ns.Name}, Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "reporter", Image: "unused-envtest-image"}}}}
	require.NoError(t, c.Create(ctx, pod))
	pod.Status.Phase = corev1.PodRunning
	require.NoError(t, c.Status().Update(ctx, pod))
	fp := &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: "kata-canary", RuntimeHandler: "kata-canary", RuntimeType: "io.containerd.kata.v2", RuntimePath: "/opt/kata/bin/shim", RuntimeConfigPath: "/opt/kata/config.toml", RuntimeSnapshotter: "devmapper", RuntimeSandboxer: "podsandbox", ContainerdNamespace: "k8s.io", KataCommit: "envtest-kata", ContainerdVersion: "2.2.0", FirecrackerVersion: "1.12.0"}
	digest := "sha256:" + strings.Repeat("a", 64)
	fp.KataPatchSetDigest, fp.GuestKernelDigest, fp.GuestRootfsDigest, fp.KataAgentDigest, fp.RuntimeConfigDigest, fp.CPUFeatureSet = digest, digest, digest, digest, digest, digest
	require.NoError(t, c.Create(ctx, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: fp.RuntimeClassName}, Handler: fp.RuntimeHandler}))
	now := time.Now().UTC().Truncate(time.Second)
	reporter := &Reporter{Client: c, APIReader: c, Namespace: ns.Name, PodName: pod.Name, PodUID: string(pod.UID), NodeName: node.Name, Now: func() time.Time { return now }, Measure: func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error) { return fp.DeepCopy(), nil }}
	start := time.Now()
	require.NoError(t, reporter.Publish(ctx, fp.RuntimeClassName))
	publishTime := time.Since(start)
	reader := Reader{APIReader: c, Namespace: ns.Name}
	start = time.Now()
	require.NoError(t, reader.Verify(ctx, node.Name, fp, now))
	verifyTime := time.Since(start)
	stale := &coordinationv1.Lease{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: leaseName(node.UID, fp.RuntimeClassName)}, stale))
	require.NotEmpty(t, stale.UID)
	now = now.Add(time.Minute)
	require.NoError(t, reporter.Publish(ctx, fp.RuntimeClassName))
	require.True(t, apierrors.IsConflict(c.Update(ctx, stale)), "stale evidence update bypassed API resourceVersion CAS")
	require.True(t, apierrors.IsConflict(c.Delete(ctx, stale, client.Preconditions{UID: &stale.UID, ResourceVersion: &stale.ResourceVersion})), "stale cleanup bypassed API precondition")
	require.NoError(t, reader.Verify(ctx, node.Name, fp, now))
	require.ErrorIs(t, reader.Verify(ctx, node.Name, fp, now.Add(TTL)), ErrIncompatible)
	reporter.Measure = func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error) {
		return nil, errors.New("measurement failed")
	}
	start = time.Now()
	require.Error(t, reporter.Publish(ctx, fp.RuntimeClassName))
	invalidateTime := time.Since(start)
	require.ErrorIs(t, reader.Verify(ctx, node.Name, fp, now), ErrIncompatible)
	pods := &corev1.PodList{}
	require.NoError(t, c.List(ctx, pods))
	require.Len(t, pods.Items, 1)
	t.Logf("private API timings: publish=%s verify=%s invalidate=%s; node UID=%s reporter UID=%s", publishTime, verifyTime, invalidateTime, node.UID, pod.UID)
}
