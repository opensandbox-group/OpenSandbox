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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

var _ = Describe("Pool pending deletion", func() {
	It("replenishes the buffer while an old Pod is held terminating", func() {
		ctx := context.Background()
		pool := stabilityTestPool(intstr.FromInt(1))
		pool.Name = "pending-deletion-regression"
		pool.UID = ""
		pool.Spec.CapacitySpec = sandboxv1alpha1.CapacitySpec{PoolMin: 1, PoolMax: 3, BufferMin: 1, BufferMax: 1}
		pool.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox", Image: "example.com/sandbox"}}}}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() {
			pods := &corev1.PodList{}
			Expect(k8sClient.List(ctx, pods, client.InNamespace(pool.Namespace), client.MatchingLabels{labelPoolName: pool.Name})).To(Succeed())
			for i := range pods.Items {
				pod := &pods.Items[i]
				pod.Finalizers = nil
				Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pool))).To(Succeed())
		})
		var old corev1.Pod
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(k8sClient.List(ctx, pods, client.InNamespace(pool.Namespace), client.MatchingLabels{labelPoolName: pool.Name})).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			old = pods.Items[0]
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		old.Finalizers = []string{"test.opensandbox.io/hold-delete"}
		Expect(k8sClient.Update(ctx, &old)).To(Succeed())
		// scale-down이 직접 삭제를 요청해야 실제 Delete expectation을 검증한다.
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).To(Succeed())
			pool.Spec.CapacitySpec.PoolMin = 0
			pool.Spec.CapacitySpec.BufferMin = 0
			pool.Spec.CapacitySpec.BufferMax = 0
			g.Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&old), &old)).To(Succeed())
			g.Expect(old.DeletionTimestamp.IsZero()).To(BeFalse())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).To(Succeed())
			pool.Spec.CapacitySpec.PoolMin = 1
			pool.Spec.CapacitySpec.BufferMin = 1
			pool.Spec.CapacitySpec.BufferMax = 1
			g.Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(k8sClient.List(ctx, pods, client.InNamespace(pool.Namespace), client.MatchingLabels{labelPoolName: pool.Name})).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(2))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&old), &old)).To(Succeed())
			g.Expect(old.DeletionTimestamp.IsZero()).To(BeFalse())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
