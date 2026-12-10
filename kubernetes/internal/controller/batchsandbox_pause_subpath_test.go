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

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func podNameEnv(name string) corev1.EnvVar {
	return corev1.EnvVar{
		Name:      name,
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
	}
}

func TestSourcePodTemplateForPause_PinsPodNameSubPathExpr(t *testing.T) {
	env := []corev1.EnvVar{
		podNameEnv("POD_NAME"),
		{Name: "LITERAL", Value: "fixed"},
		{Name: "NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-abc"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name:         "init",
				Env:          []corev1.EnvVar{podNameEnv("POD_NAME")},
				VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace", SubPathExpr: "$(POD_NAME)"}},
			}},
			Containers: []corev1.Container{{
				Name: "sandbox",
				Env:  env,
				VolumeMounts: []corev1.VolumeMount{
					{Name: "workspace", MountPath: "/workspace", SubPathExpr: "$(POD_NAME)"},
					{Name: "workspace", MountPath: "/data", SubPathExpr: "data/$(POD_NAME)/home"},
					{Name: "workspace", MountPath: "/escaped", SubPathExpr: "$$(POD_NAME)"},
					{Name: "workspace", MountPath: "/literal", SubPathExpr: "$(LITERAL)"},
					{Name: "workspace", MountPath: "/namespace", SubPathExpr: "$(NAMESPACE)"},
					{Name: "workspace", MountPath: "/missing", SubPathExpr: "$(MISSING)"},
					{Name: "workspace", MountPath: "/unclosed", SubPathExpr: "$(POD_NAME"},
					{Name: "workspace", MountPath: "/static", SubPath: "static"},
				},
			}},
		},
	}

	template := sourcePodTemplateForPause(pod)
	require.NotNil(t, template)

	initMounts := template.Spec.InitContainers[0].VolumeMounts
	assert.Equal(t, "pool-abc", initMounts[0].SubPath)
	assert.Empty(t, initMounts[0].SubPathExpr)

	mounts := template.Spec.Containers[0].VolumeMounts
	assert.Equal(t, "pool-abc", mounts[0].SubPath)
	assert.Empty(t, mounts[0].SubPathExpr)
	assert.Equal(t, "data/pool-abc/home", mounts[1].SubPath)
	assert.Empty(t, mounts[1].SubPathExpr)
	for _, unsupported := range mounts[2:7] {
		assert.Empty(t, unsupported.SubPath, unsupported.MountPath)
		assert.NotEmpty(t, unsupported.SubPathExpr, unsupported.MountPath)
	}
	assert.Equal(t, "static", mounts[7].SubPath)
	assert.Empty(t, mounts[7].SubPathExpr)

	assert.Equal(t, env, template.Spec.Containers[0].Env, "env must keep the field reference")
	assert.Equal(t, "$(POD_NAME)", pod.Spec.Containers[0].VolumeMounts[0].SubPathExpr, "source pod must not be mutated")
}

func TestSourcePodTemplateForPause_LastDuplicateEnvWins(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-abc"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "sandbox",
				Env: []corev1.EnvVar{
					podNameEnv("POD_NAME"),
					{Name: "POD_NAME", Value: "override"},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace", SubPathExpr: "$(POD_NAME)"}},
			}},
		},
	}

	mount := sourcePodTemplateForPause(pod).Spec.Containers[0].VolumeMounts[0]
	assert.Empty(t, mount.SubPath)
	assert.Equal(t, "$(POD_NAME)", mount.SubPathExpr)
}

func TestSourcePodTemplateForPause_SkipsPodScopedVolumes(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-abc"},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared"}}},
				{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "ephemeral", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}},
				{Name: "inline-csi", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "example.csi"}}},
			},
			Containers: []corev1.Container{{
				Name: "sandbox",
				Env:  []corev1.EnvVar{podNameEnv("POD_NAME")},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "workspace", MountPath: "/workspace", SubPathExpr: "$(POD_NAME)"},
					{Name: "scratch", MountPath: "/scratch", SubPathExpr: "$(POD_NAME)"},
					{Name: "ephemeral", MountPath: "/ephemeral", SubPathExpr: "$(POD_NAME)"},
					{Name: "inline-csi", MountPath: "/csi", SubPathExpr: "$(POD_NAME)"},
				},
			}},
		},
	}

	mounts := sourcePodTemplateForPause(pod).Spec.Containers[0].VolumeMounts
	assert.Equal(t, "pool-abc", mounts[0].SubPath)
	assert.Empty(t, mounts[0].SubPathExpr)
	for _, podScoped := range mounts[1:] {
		assert.Empty(t, podScoped.SubPath, podScoped.MountPath)
		assert.Equal(t, "$(POD_NAME)", podScoped.SubPathExpr, podScoped.MountPath)
	}
}
