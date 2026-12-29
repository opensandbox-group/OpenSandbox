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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestBuildRestorePodTemplateUsesTrustedManifestAndImage(t *testing.T) {
	runtimeClass := "kata-fc-restore-canary"
	bs := &sandboxv1alpha1.BatchSandbox{Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{RuntimeClassName: &runtimeClass, Containers: []corev1.Container{{Name: "sandbox", Image: "old", Command: []string{"old"}}}}}}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{Status: sandboxv1alpha1.SandboxSnapshotStatus{RestoreManifestDigest: "sha256:" + repeatedRestoreHex, RestoreImageRef: "osb-vm-snap/snap-1", SourceNodeName: "node-221"}}
	got, err := BuildRestorePodTemplate(bs, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if got.Annotations[AnnotationKataRestoreManifest] != snapshot.Status.RestoreManifestDigest {
		t.Fatalf("restore manifest annotation=%q", got.Annotations[AnnotationKataRestoreManifest])
	}
	if got.Spec.Containers[0].Image != snapshot.Status.RestoreImageRef || got.Spec.Containers[0].ImagePullPolicy != corev1.PullNever {
		t.Fatalf("unexpected restore image policy: %+v", got.Spec.Containers[0])
	}
	if got.Spec.NodeSelector["kubernetes.io/hostname"] != "node-221" {
		t.Fatalf("node selector=%v", got.Spec.NodeSelector)
	}
	if _, ok := got.Annotations[AnnotationContainerdRestore]; ok {
		t.Fatal("reserved containerd restore annotation must be absent")
	}
}

func TestBuildRestorePodTemplateReplaysCheckpointedProcessArgs(t *testing.T) {
	runtimeClass := "kata-fc-restore-canary"
	bs := &sandboxv1alpha1.BatchSandbox{Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{RuntimeClassName: &runtimeClass, Containers: []corev1.Container{{Name: "sandbox", Image: "old", Command: []string{"stale"}, Args: []string{"stale-arg"}}}}}}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{Status: sandboxv1alpha1.SandboxSnapshotStatus{
		RestoreManifestDigest: "sha256:" + repeatedRestoreHex,
		RestoreImageRef:       "osb-vm-snap/snap-1",
		SourceNodeName:        "node-221",
		WorkloadProcessArgs:   []string{"/opt/opensandbox/bootstrap.sh", "/opt/opensandbox/continuity-canary"},
	}}
	got, err := BuildRestorePodTemplate(bs, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	container := got.Spec.Containers[0]
	if len(container.Command) != 1 || container.Command[0] != "/opt/opensandbox/bootstrap.sh" {
		t.Fatalf("restore command = %#v, want the checkpointed entrypoint", container.Command)
	}
	if len(container.Args) != 1 || container.Args[0] != "/opt/opensandbox/continuity-canary" {
		t.Fatalf("restore args = %#v, want the checkpointed arguments", container.Args)
	}
	// The template must not alias the snapshot status slice.
	container.Args[0] = "mutated"
	if snapshot.Status.WorkloadProcessArgs[1] != "/opt/opensandbox/continuity-canary" {
		t.Fatal("restore template aliases checkpointed process args")
	}
}

func TestBuildRestorePodTemplateOmitsCommandWithoutCheckpointedArgs(t *testing.T) {
	runtimeClass := "kata-fc-restore-canary"
	bs := &sandboxv1alpha1.BatchSandbox{Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{RuntimeClassName: &runtimeClass, Containers: []corev1.Container{{Name: "sandbox", Image: "old", Command: []string{"stale"}}}}}}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{Status: sandboxv1alpha1.SandboxSnapshotStatus{RestoreManifestDigest: "sha256:" + repeatedRestoreHex, RestoreImageRef: "osb-vm-snap/snap-1", SourceNodeName: "node-221"}}
	got, err := BuildRestorePodTemplate(bs, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Containers[0].Command) != 0 || len(got.Spec.Containers[0].Args) != 0 {
		t.Fatalf("restore template invented a command: %#v", got.Spec.Containers[0])
	}
}

func TestBuildRestorePodTemplateRejectsIncompleteSnapshot(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "restore"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox"}}}}}}
	if _, err := BuildRestorePodTemplate(bs, &sandboxv1alpha1.SandboxSnapshot{}); err == nil {
		t.Fatal("expected incomplete snapshot metadata to fail closed")
	}
}

func TestBuildRestorePodTemplateRejectsUntrustedPlacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.PodTemplateSpec, *sandboxv1alpha1.SandboxSnapshot)
	}{
		{"missing source node", func(_ *corev1.PodTemplateSpec, s *sandboxv1alpha1.SandboxSnapshot) { s.Status.SourceNodeName = "" }},
		{"malformed manifest digest", func(_ *corev1.PodTemplateSpec, s *sandboxv1alpha1.SandboxSnapshot) {
			s.Status.RestoreManifestDigest = "local/path"
		}},
		{"invalid digest hex", func(_ *corev1.PodTemplateSpec, s *sandboxv1alpha1.SandboxSnapshot) {
			s.Status.RestoreManifestDigest = "sha256:" + strings.Repeat("z", 64)
		}},
		{"prebound other node", func(p *corev1.PodTemplateSpec, _ *sandboxv1alpha1.SandboxSnapshot) { p.Spec.NodeName = "node-219" }},
		{"selected other node", func(p *corev1.PodTemplateSpec, _ *sandboxv1alpha1.SandboxSnapshot) {
			p.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "node-219"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimeClass := "kata-fc-restore-canary"
			bs := &sandboxv1alpha1.BatchSandbox{Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{RuntimeClassName: &runtimeClass, Containers: []corev1.Container{{Name: "sandbox", Image: "old"}}}}}}
			snapshot := &sandboxv1alpha1.SandboxSnapshot{Status: sandboxv1alpha1.SandboxSnapshotStatus{RestoreManifestDigest: "sha256:" + repeatedRestoreHex, RestoreImageRef: "osb-vm-snap/snap-1", SourceNodeName: "node-221"}}
			tc.mutate(bs.Spec.Template, snapshot)
			if _, err := BuildRestorePodTemplate(bs, snapshot); err == nil {
				t.Fatal("invalid node-local restore input must fail closed")
			}
		})
	}
}

const repeatedRestoreHex = "0000000000000000000000000000000000000000000000000000000000000000"
