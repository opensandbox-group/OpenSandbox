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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestRestoreExecdProbeBeforePodReady(t *testing.T) {
	for _, tc := range []struct {
		name, node, address string
		phase               corev1.PodPhase
		hostNetwork         bool
		readyDuringProbe    bool
		probeFails          bool
		addressChanges      bool
		containerChanges    bool
		missingContainerID  bool
		wantProbe           bool
		wantEndpoint        string
	}{
		{name: "Ready while probing", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, readyDuringProbe: true, wantProbe: true, wantEndpoint: `["10.250.0.42"]`},
		{name: "still not Ready", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, wantProbe: true},
		{name: "Ready but probe fails", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, readyDuringProbe: true, probeFails: true, wantProbe: true},
		{name: "Ready but different IP", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, readyDuringProbe: true, addressChanges: true, wantProbe: true},
		{name: "Ready but container restarted", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, readyDuringProbe: true, containerChanges: true, wantProbe: true},
		{name: "no known running container", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, missingContainerID: true},
		{name: "not Running", node: "node-221", address: "10.250.0.42", phase: corev1.PodPending},
		{name: "not scheduled", address: "10.250.0.42", phase: corev1.PodRunning},
		{name: "no valid IP", node: "node-221", address: "invalid", phase: corev1.PodRunning},
		{name: "host network", node: "node-221", address: "10.250.0.42", phase: corev1.PodRunning, hostNetwork: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			bs.Spec.Template.Spec.HostNetwork = tc.hostNetwork
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&corev1.Pod{}).Build()
			executor := &KubernetesRestoreExecutor{Client: store, RuntimeInfoVerifier: restoreFixtureRuntimeInfo}
			for range 2 { // Create, then remove the restore scheduling gate.
				phase, _, err := executor.Execute(ctx, bs)
				require.NoError(t, err)
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
			}
			pod := &corev1.Pod{}
			require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
			pod.UID = "restore-pod-uid"
			pod.Spec.NodeName = tc.node
			require.NoError(t, store.Update(ctx, pod))
			pod.Status = corev1.PodStatus{Phase: tc.phase, PodIP: tc.address, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}}
			if !tc.missingContainerID {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: pod.Spec.Containers[0].Name, ContainerID: "containerd://original", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			}
			require.NoError(t, store.Status().Update(ctx, pod))

			probed := false
			executor.HealthProbe = func(probeCtx context.Context, observed *corev1.Pod) error {
				probed = true
				require.Equal(t, pod.UID, observed.UID)
				require.Equal(t, corev1.ConditionFalse, observed.Status.Conditions[0].Status)
				deadline, ok := probeCtx.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 200*time.Millisecond)
				if tc.readyDuringProbe {
					pod.Status.Conditions[0].Status = corev1.ConditionTrue
					if tc.addressChanges {
						pod.Status.PodIP = "10.250.0.43"
					}
					if tc.containerChanges {
						pod.Status.ContainerStatuses[0].ContainerID = "containerd://replacement"
					}
					require.NoError(t, store.Status().Update(ctx, pod))
				}
				if tc.probeFails {
					return errors.New("execd not healthy")
				}
				return nil
			}
			phase, _, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			if tc.wantEndpoint != "" {
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, phase)
			} else {
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
			}
			require.Equal(t, tc.wantProbe, probed)
			current := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), current))
			require.Equal(t, tc.wantEndpoint, current.Annotations[annotationSandboxEndpoints])
		})
	}
}
