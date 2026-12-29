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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// The warm prebuilt Pod is the same trusted restore contract as the request
// template: one container, no captured env or mounts, restored image, recorded
// command line, and an execd readiness probe.
func TestBuildPrebuiltRestorePodTemplateCanonicalizesSource(t *testing.T) {
	bs, snapshot, _ := restoreExecutorObjects(t, nil)
	source := bs.Spec.Template.DeepCopy()
	source.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox"}}
	source.Spec.Volumes = []corev1.Volume{{Name: "data"}}
	source.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "CAPTURED", Value: "1"}}
	source.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
	snapshot.Status.WorkloadProcessArgs = []string{"/bin/server", "--port=8080"}

	template, err := BuildPrebuiltRestorePodTemplate(source, snapshot)
	require.NoError(t, err)
	require.Len(t, template.Spec.Containers, 1)
	require.Empty(t, template.Spec.InitContainers)
	require.Empty(t, template.Spec.Volumes)
	require.Empty(t, template.Spec.Containers[0].Env)
	require.Empty(t, template.Spec.Containers[0].VolumeMounts)
	require.Equal(t, snapshot.Status.RestoreImageRef, template.Spec.Containers[0].Image)
	require.Equal(t, corev1.PullNever, template.Spec.Containers[0].ImagePullPolicy)
	require.Equal(t, []string{"/bin/server"}, template.Spec.Containers[0].Command)
	require.Equal(t, []string{"--port=8080"}, template.Spec.Containers[0].Args)
	require.Equal(t, "node-221", template.Spec.NodeSelector["kubernetes.io/hostname"])
	require.Equal(t, snapshot.Status.RestoreManifestDigest, template.Annotations[AnnotationKataRestoreManifest])
	require.NotNil(t, template.Spec.Containers[0].ReadinessProbe)
	require.Equal(t, "/ping", template.Spec.Containers[0].ReadinessProbe.HTTPGet.Path)
	require.Equal(t, int32(defaultExecdPort), template.Spec.Containers[0].ReadinessProbe.HTTPGet.Port.IntVal)
}

func TestWarmMappingPrebuildsGatedRestorePod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	snapshot.Status.RestoreWorkloadTemplate = bs.Spec.Template.DeepCopy()
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	reconciler := &WarmMappingReconciler{Client: store}

	require.NoError(t, reconciler.ensurePrebuiltRestorePod(context.Background(), &sandboxv1alpha1.WarmMapping{}, snapshot))
	// Repeated reconciles must converge on the same Pod.
	require.NoError(t, reconciler.ensurePrebuiltRestorePod(context.Background(), &sandboxv1alpha1.WarmMapping{}, snapshot))

	name := prebuiltRestorePodName(string(snapshot.UID))
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKey{Namespace: snapshot.Namespace, Name: name}, pod))
	require.True(t, hasRestoreSchedulingGate(pod))
	require.Equal(t, "true", pod.Labels[LabelPrebuiltRestorePod])
	require.Equal(t, string(snapshot.UID), pod.Labels[LabelPrebuiltRestoreSnapshotUID])
	require.True(t, prebuiltRestorePodOwnedBySnapshot(pod, snapshot))

	// A gated prebuilt Pod must not carry restore-consumer identity: otherwise
	// snapshot deletion would wait for a Pod that only owner-reference GC can
	// remove after the finalizer clears.
	require.NotEqual(t, string(snapshot.UID), pod.Annotations[AnnotationRestoreSnapshotUID])
	require.NotEqual(t, "true", pod.Annotations[annotationRestorePod])

	list := &corev1.PodList{}
	require.NoError(t, store.List(context.Background(), list, client.InNamespace(snapshot.Namespace)))
	require.Len(t, list.Items, 1)
}

func TestWarmMappingSkipsPrebuildWithoutRecordedTemplate(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	reconciler := &WarmMappingReconciler{Client: store}

	require.NoError(t, reconciler.ensurePrebuiltRestorePod(context.Background(), &sandboxv1alpha1.WarmMapping{}, snapshot))
	list := &corev1.PodList{}
	require.NoError(t, store.List(context.Background(), list, client.InNamespace(snapshot.Namespace)))
	require.Empty(t, list.Items)
}

func TestRestoreAdoptsPrebuiltPod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	snapshot.Status.RestoreWorkloadTemplate = bs.Spec.Template.DeepCopy()
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	warm := &WarmMappingReconciler{Client: store}
	require.NoError(t, warm.ensurePrebuiltRestorePod(context.Background(), &sandboxv1alpha1.WarmMapping{}, snapshot))

	prebuiltName := prebuiltRestorePodName(string(snapshot.UID))
	executor := &KubernetesRestoreExecutor{Client: store, RuntimeInfoVerifier: restoreFixtureRuntimeInfo}
	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)

	adopted := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: prebuiltName}, adopted))
	owner := metav1.GetControllerOf(adopted)
	require.NotNil(t, owner)
	require.Equal(t, bs.UID, owner.UID)
	require.Empty(t, adopted.Spec.SchedulingGates)
	require.Equal(t, bs.Name, adopted.Labels[labelBatchSandboxNameKey])
	require.Equal(t, "0", adopted.Labels[labelBatchSandboxPodIndexKey])

	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.Equal(t, prebuiltName, current.Annotations[AnnotationRestorePodName])

	// Adoption replaces creation: no second, deterministic Pod exists.
	err = store.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, &corev1.Pod{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestRestoreDoesNotAdoptMismatchedPrebuiltPod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	snapshot.Status.RestoreWorkloadTemplate = bs.Spec.Template.DeepCopy()
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	warm := &WarmMappingReconciler{Client: store}
	require.NoError(t, warm.ensurePrebuiltRestorePod(context.Background(), &sandboxv1alpha1.WarmMapping{}, snapshot))

	prebuiltName := prebuiltRestorePodName(string(snapshot.UID))
	prebuilt := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: prebuiltName}, prebuilt))
	prebuilt.Spec.Containers[0].Image = "different/image"
	require.NoError(t, store.Update(context.Background(), prebuilt))

	executor := &KubernetesRestoreExecutor{Client: store, RuntimeInfoVerifier: restoreFixtureRuntimeInfo}
	phase, _, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)

	created := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, created))
	require.True(t, hasRestoreSchedulingGate(created))
	untouched := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: prebuiltName}, untouched))
	require.True(t, prebuiltRestorePodOwnedBySnapshot(untouched, snapshot))
}
