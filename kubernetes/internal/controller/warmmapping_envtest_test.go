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
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("WarmMapping lifecycle", func() {
	It("persists consumers and responds to node loss through the manager watch", func() {
		suffix := string(uuid.NewUUID())[:8]
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "warm-env-" + suffix}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "warm-node-" + suffix}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed()) })
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		source := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: namespace.Name}, Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "unused-source", RuntimeClassName: "kata-fc", Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}}}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		source.Status = sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed, ObservedGeneration: source.Generation, SourceNodeName: node.Name}
		Expect(k8sClient.Status().Update(ctx, source)).To(Succeed())
		mapping := &sandboxv1alpha1.WarmMapping{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: namespace.Name}, Spec: sandboxv1alpha1.WarmMappingSpec{SnapshotName: source.Name, NodeName: node.Name}}
		Expect(k8sClient.Create(ctx, mapping)).To(Succeed())
		key := client.ObjectKeyFromObject(mapping)
		Eventually(func(g Gomega) {
			g.Expect(k8sManager.GetAPIReader().Get(ctx, key, mapping)).To(Succeed())
			g.Expect(mapping.Finalizers).To(ContainElement(snapshotuse.WarmConsumerFinalizer))
			g.Expect(mapping.Status.OperationID).To(BeEmpty())
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sManager.GetAPIReader().Get(ctx, key, mapping)).To(Succeed())
			g.Expect(mapping.Status.Phase).To(Equal(sandboxv1alpha1.WarmMappingPhaseFailed))
			g.Expect(mapping.Status.ErrorCode).To(Equal("WARM_NODE_UNAVAILABLE"))
			g.Expect(mapping.Status.CleanupPending).To(BeFalse())
			g.Expect(mapping.Status.Binding).To(BeNil())
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Delete(ctx, mapping)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sManager.GetAPIReader().Get(ctx, key, &sandboxv1alpha1.WarmMapping{}))
		}, 5*time.Second, 50*time.Millisecond).Should(BeTrue())
	})
})
