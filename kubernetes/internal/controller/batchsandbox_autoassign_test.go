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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	poolassign "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/poolassign"
)

func autoAssignPool(image string) *sandboxv1alpha1.Pool {
	return &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-python", Namespace: "default"},
		Spec: sandboxv1alpha1.PoolSpec{
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "sandbox", Image: image}},
			}},
			CapacitySpec: sandboxv1alpha1.CapacitySpec{BufferMax: 2, BufferMin: 1, PoolMax: 5, PoolMin: 2},
		},
	}
}

func autoAssignBatchSandbox(poolRef string, image string) *sandboxv1alpha1.BatchSandbox {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx-auto-assign", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(int32(1)),
			PoolRef:  poolRef,
		},
	}
	if image != "" {
		bs.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: image}},
		}}
	}
	return bs
}

func TestAssignPoolClearsTemplate(t *testing.T) {
	tests := []struct {
		name     string
		template string
	}{
		{
			name:     "sandbox with template matching the pool image",
			template: "python:3.10",
		},
		{
			name:     "sandbox without template",
			template: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := autoAssignPool("python:3.10")
			sbx := autoAssignBatchSandbox("*", tt.template)
			c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(pool, sbx).Build()
			r := &BatchSandboxReconciler{
				Client:       c,
				Scheme:       testscheme,
				Recorder:     record.NewFakeRecorder(10),
				ProfileStore: poolassign.NewProfileStore(),
			}

			updated, err := r.assignPool(context.Background(), sbx, poolassign.DefaultProfileName)
			if err != nil {
				t.Fatalf("assignPool() error = %v", err)
			}
			if !updated {
				t.Fatalf("assignPool() updated = false, want true")
			}

			got := &sandboxv1alpha1.BatchSandbox{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(sbx), got); err != nil {
				t.Fatalf("get BatchSandbox: %v", err)
			}
			if got.Spec.PoolRef != "pool-python" {
				t.Errorf("PoolRef = %q, want %q", got.Spec.PoolRef, "pool-python")
			}
			// PoolReconciler only allocates sandboxes without a template.
			if got.Spec.Template != nil {
				t.Errorf("Template was not cleared after assignment")
			}
		})
	}
}

func TestAssignPoolKeepsTemplateWhenNoPoolMatches(t *testing.T) {
	pool := autoAssignPool("node:18")
	sbx := autoAssignBatchSandbox("*", "python:3.10")
	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(pool, sbx).Build()
	r := &BatchSandboxReconciler{
		Client:       c,
		Scheme:       testscheme,
		Recorder:     record.NewFakeRecorder(10),
		ProfileStore: poolassign.NewProfileStore(),
	}

	updated, err := r.assignPool(context.Background(), sbx, poolassign.DefaultProfileName)
	if err == nil {
		t.Fatalf("assignPool() error = nil, want no eligible pool error")
	}
	if updated {
		t.Fatalf("assignPool() updated = true, want false")
	}

	got := &sandboxv1alpha1.BatchSandbox{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(sbx), got); err != nil {
		t.Fatalf("get BatchSandbox: %v", err)
	}
	if got.Spec.PoolRef != "*" {
		t.Errorf("PoolRef = %q, want %q", got.Spec.PoolRef, "*")
	}
	if got.Spec.Template == nil {
		t.Errorf("Template was cleared although no Pool was assigned")
	}
}
