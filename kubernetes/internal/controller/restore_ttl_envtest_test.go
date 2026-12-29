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

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Restored sandbox TTL lifecycle", func() {
	var key client.ObjectKey
	var direct client.Client
	BeforeEach(func() {
		var err error
		direct, err = client.New(cfg, client.Options{Scheme: k8sManager.GetScheme()})
		Expect(err).NotTo(HaveOccurred())
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "restore-ttl-"}}
		Expect(direct.Create(ctx, ns)).To(Succeed())
		bs := restoreTestBatchSandbox("consumer", "source-absent")
		bs.Namespace, bs.UID = ns.Name, ""
		Expect(direct.Create(ctx, bs)).To(Succeed())
		key = client.ObjectKeyFromObject(bs)
		// A missing source reaches terminal failure without creating runtime Pods.
		Eventually(func() sandboxv1alpha1.BatchSandboxPhase {
			current := &sandboxv1alpha1.BatchSandbox{}
			if direct.Get(ctx, key, current) != nil {
				return ""
			}
			return current.Status.Phase
		}, 10*time.Second, 50*time.Millisecond).Should(Equal(sandboxv1alpha1.BatchSandboxPhaseFailed))
		DeferCleanup(func() {
			current := &sandboxv1alpha1.BatchSandbox{}
			if err := direct.Get(context.Background(), key, current); err == nil {
				Expect(client.IgnoreNotFound(direct.Delete(context.Background(), current))).To(Succeed())
			}
			Expect(client.IgnoreNotFound(direct.Delete(context.Background(), ns))).To(Succeed())
		})
	})
	setExpiration := func(deadline *metav1.Time) {
		Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			current := &sandboxv1alpha1.BatchSandbox{}
			if err := direct.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.ExpireTime = deadline
			return direct.Update(ctx, current)
		})).To(Succeed())
	}
	exists := func() bool {
		return direct.Get(ctx, key, &sandboxv1alpha1.BatchSandbox{}) == nil
	}
	isGone := func() bool {
		return apierrors.IsNotFound(direct.Get(ctx, key, &sandboxv1alpha1.BatchSandbox{}))
	}
	for _, phase := range []sandboxv1alpha1.BatchSandboxPhase{sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed} {
		It("automatically expires terminal "+string(phase)+" without a source snapshot", func() {
			Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				current := &sandboxv1alpha1.BatchSandbox{}
				if err := direct.Get(ctx, key, current); err != nil {
					return err
				}
				current.Status.Phase = phase
				return direct.Status().Update(ctx, current)
			})).To(Succeed())
			deadline := metav1.NewTime(time.Now().Add(4 * time.Second))
			setExpiration(&deadline)
			Consistently(exists, time.Second, 50*time.Millisecond).Should(BeTrue())
			// Only the manager's watch and TTL requeue drive deletion after this write.
			Eventually(isGone, 8*time.Second, 50*time.Millisecond).Should(BeTrue())
			pods := &corev1.PodList{}
			Expect(direct.List(ctx, pods, client.InNamespace(key.Namespace))).To(Succeed())
			Expect(pods.Items).To(BeEmpty())
			snaps := &sandboxv1alpha1.SandboxSnapshotList{}
			Expect(direct.List(ctx, snaps, client.InNamespace(key.Namespace))).To(Succeed())
			Expect(snaps.Items).To(BeEmpty())
		})
	}
	It("preserves a renewed consumer past its former deadline and expires at the new deadline", func() {
		original := metav1.NewTime(time.Now().Add(4 * time.Second))
		setExpiration(&original)
		renewed := metav1.NewTime(time.Now().Add(8 * time.Second))
		setExpiration(&renewed)
		Consistently(exists, 5*time.Second, 50*time.Millisecond).Should(BeTrue())
		Eventually(isGone, 7*time.Second, 50*time.Millisecond).Should(BeTrue())
	})
	It("preserves a consumer after expiration is removed", func() {
		original := metav1.NewTime(time.Now().Add(3 * time.Second))
		setExpiration(&original)
		setExpiration(nil)
		Consistently(exists, 4*time.Second, 50*time.Millisecond).Should(BeTrue())
	})
})
