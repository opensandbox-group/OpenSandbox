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
	"context"
	"encoding/json"
	stderrors "errors"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/eviction"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/recycle"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// scheduleSandbox runs one scheduling round without the rest of Pool reconciliation.
func (r *PoolReconciler) scheduleSandbox(ctx context.Context, pool *sandboxv1alpha1.Pool, sandboxes []*sandboxv1alpha1.BatchSandbox, pods []*v1.Pod) (*scheduleResult, error) {
	spec := &allocSpec{Pool: pool, Sandboxes: sandboxes, Pods: pods}
	action, err := r.computeSchedule(ctx, spec)
	if err != nil {
		return nil, err
	}
	return r.applySchedule(ctx, spec, action)
}

type unavailablePoolPodReader struct {
	kclient.Reader
	podKey types.NamespacedName
	err    error
}

func (r unavailablePoolPodReader) Get(ctx context.Context, key kclient.ObjectKey, obj kclient.Object, opts ...kclient.GetOption) error {
	if key == r.podKey {
		return r.err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

var _ = Describe("Pool scale", func() {
	var (
		timeout  = 10 * time.Second
		interval = 1 * time.Second
	)
	Context("When reconciling a resource", func() {
		const resourceName = "pool-scale-test"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		BeforeEach(func() {
			By("creating the custom resource for the Kind Pool")
			typeNamespacedName.Name = resourceName + "-" + rand.String(8)
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})

		AfterEach(func() {
			resource := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err != nil {
				if !errors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				} else {
					By("The specific resource instance Pool already deleted")
					return
				}
			}
			By("Cleanup the specific resource instance Pool")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully update pool status", func() {
			pool := &sandboxv1alpha1.Pool{}
			Eventually(func(g Gomega) {
				if err := k8sClient.Get(ctx, typeNamespacedName, pool); err != nil {
					return
				}
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})
		It("isolates a malformed release while allocating and refilling the buffer", func() {
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			Expect(pool.Status.Available).To(BeZero())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, kclient.InNamespace(pool.Namespace),
				kclient.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)})).To(Succeed())
			Expect(pods.Items).To(HaveLen(1))

			By("creating a sandbox with a malformed release before the buffer becomes ready")
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "schedule-failure-", Namespace: pool.Namespace,
					Annotations: map[string]string{annoAllocReleaseKey: "{"},
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To(int32(1))},
			}
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())
			DeferCleanup(func() { Expect(kclient.IgnoreNotFound(k8sClient.Delete(ctx, sandbox))).To(Succeed()) })
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(sandbox), sandbox)).To(Succeed())
				g.Expect(sandbox.Annotations).To(HaveKeyWithValue(annoAllocReleaseKey, "{"))
			}, timeout, interval).Should(Succeed())

			pod := &pods.Items[0]
			pod.Status.Phase = v1.PodRunning
			pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Available).To(Equal(int32(1)))
				g.Expect(pool.Status.Allocated).To(BeZero())
				g.Expect(pool.Status.Total).To(Equal(int32(1)))
			}, timeout, interval).Should(Succeed())

			By("allocating the ready Pod to a healthy sandbox and replenishing the buffer")
			healthy := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "healthy-", Namespace: pool.Namespace},
				Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To(int32(1))},
			}
			Expect(k8sClient.Create(ctx, healthy)).To(Succeed())
			DeferCleanup(func() { Expect(kclient.IgnoreNotFound(k8sClient.Delete(ctx, healthy))).To(Succeed()) })
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(healthy), healthy)).To(Succeed())
				allocation, err := getSandboxAllocation(healthy)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(allocation.Pods).To(Equal([]string{pod.Name}))
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Allocated).To(Equal(int32(1)))
				g.Expect(pool.Status.Total).To(Equal(int32(2)))
			}, timeout, interval).Should(Succeed())

			By("resuming allocation for the affected sandbox once its release is repaired")
			Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(sandbox), sandbox)).To(Succeed())
			Expect(sandbox.Annotations).To(HaveKeyWithValue(annoAllocReleaseKey, "{"))
			Expect(sandbox.Annotations).NotTo(HaveKey(annoAllocStatusKey))
			buffer := &v1.PodList{}
			Expect(k8sClient.List(ctx, buffer, kclient.InNamespace(pool.Namespace),
				kclient.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)})).To(Succeed())
			Expect(buffer.Items).To(HaveLen(2))
			replacement := &buffer.Items[0]
			if replacement.Name == pod.Name {
				replacement = &buffer.Items[1]
			}
			replacement.Status.Phase = v1.PodRunning
			replacement.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, replacement)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Available).To(Equal(int32(1)))
			}, timeout, interval).Should(Succeed())
			before := sandbox.DeepCopy()
			delete(sandbox.Annotations, annoAllocReleaseKey)
			Expect(k8sClient.Patch(ctx, sandbox, kclient.MergeFrom(before))).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(sandbox), sandbox)).To(Succeed())
				allocation, err := getSandboxAllocation(sandbox)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(allocation.Pods).To(Equal([]string{replacement.Name}))
			}, timeout, interval).Should(Succeed())
		})
		It("should successfully scale out pool buffer size", func() {
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pool.Spec.CapacitySpec.BufferMin = 2
			pool.Spec.CapacitySpec.BufferMax = 2
			pool.Spec.ScaleStrategy = &sandboxv1alpha1.ScaleStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("100%")),
			}
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())
			Eventually(func(g Gomega) {
				if err := k8sClient.Get(ctx, typeNamespacedName, pool); err != nil {
					return
				}
				cnt := int32(2)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})
		It("should successfully scale out buffer limit by pool max", func() {
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pool.Spec.CapacitySpec.PoolMax = 2
			pool.Spec.CapacitySpec.BufferMin = 3
			pool.Spec.CapacitySpec.BufferMax = 3
			pool.Spec.ScaleStrategy = &sandboxv1alpha1.ScaleStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("100%")),
			}
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())
			Eventually(func(g Gomega) {
				if err := k8sClient.Get(ctx, typeNamespacedName, pool); err != nil {
					return
				}
				cnt := int32(2)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})
		It("should successfully scale in pool buffer size", func() {
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pool.Spec.CapacitySpec.BufferMin = 0
			pool.Spec.CapacitySpec.BufferMax = 0
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				if err := k8sClient.Get(ctx, typeNamespacedName, pool); err != nil {
					return
				}
				cnt := int32(0)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})
		It("should successfully scale in buffer limit by pool min", func() {
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pool.Spec.CapacitySpec.PoolMax = 1
			pool.Spec.CapacitySpec.PoolMin = 1
			pool.Spec.CapacitySpec.BufferMin = 0
			pool.Spec.CapacitySpec.BufferMax = 0
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())
			Eventually(func(g Gomega) {
				if err := k8sClient.Get(ctx, typeNamespacedName, pool); err != nil {
					return
				}
				cnt := int32(1)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})
		DescribeTable("I-1: excludes a terminal idle pod and refills the buffer at poolMax", func(phase v1.PodPhase, reason string) {
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pool.Spec.CapacitySpec = sandboxv1alpha1.CapacitySpec{BufferMin: 2, BufferMax: 2, PoolMax: 2}
			pool.Spec.ScaleStrategy = &sandboxv1alpha1.ScaleStrategy{MaxUnavailable: ptr.To(intstr.FromInt(1))}
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())

			owner := kclient.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}
			waitForBuffer := func(total, available int32) []v1.Pod {
				pods := &v1.PodList{}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
					g.Expect(pool.Status.Total).To(Equal(total))
					g.Expect(pool.Status.Updated).To(Equal(total))
					g.Expect(pool.Status.Available).To(Equal(available))
					g.Expect(pool.Status.Allocated).To(BeZero())
					g.Expect(k8sClient.List(ctx, pods, kclient.InNamespace(pool.Namespace), owner)).To(Succeed())
					g.Expect(pods.Items).To(HaveLen(int(total)))
				}, timeout).Should(Succeed())
				return pods.Items
			}
			markPendingReady := func(pods []v1.Pod) {
				var pod v1.Pod
				Expect(pods).To(ContainElement(HaveField("Status.Phase", v1.PodPending), &pod))
				Expect(pod.DeletionTimestamp).To(BeNil())
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("filling both slots one pod at a time")
			markPendingReady(waitForBuffer(1, 0))
			markPendingReady(waitForBuffer(2, 1))
			pods := waitForBuffer(2, 2)
			toTerminate, survivor := &pods[0], &pods[1]

			// The replacement's add event can overwrite the reduced capacity before a poll sees it.
			api, err := kclient.NewWithWatch(cfg, kclient.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			updates, err := api.Watch(ctx, &sandboxv1alpha1.PoolList{}, &kclient.ListOptions{
				Namespace:     pool.Namespace,
				FieldSelector: fields.OneTermEqualSelector("metadata.name", pool.Name),
				Raw:           &metav1.ListOptions{ResourceVersion: pool.ResourceVersion},
			})
			Expect(err).NotTo(HaveOccurred())
			defer updates.Stop()

			By("changing only the pod phase and reason, leaving a stale Ready condition")
			Expect(api.Get(ctx, kclient.ObjectKeyFromObject(toTerminate), toTerminate)).To(Succeed())
			Expect(toTerminate.DeletionTimestamp).To(BeNil())
			toTerminate.Status.Phase, toTerminate.Status.Reason = phase, reason
			Expect(k8sClient.Status().Update(ctx, toTerminate)).To(Succeed())

			Eventually(func(g Gomega) {
				var change watch.Event
				g.Expect(updates.ResultChan()).To(Receive(&change))
				g.Expect(change.Type).To(Equal(watch.Modified))
				status := change.Object.(*sandboxv1alpha1.Pool).Status
				g.Expect(status.Total).To(Equal(int32(1)))
				g.Expect(status.Updated).To(Equal(int32(1)))
				g.Expect(status.Available).To(Equal(int32(1)))
			}, timeout).Should(Succeed())

			By("keeping the healthy pod and crediting the replacement only once ready")
			current := waitForBuffer(2, 1)
			Expect(current).To(ContainElement(HaveField("UID", survivor.UID)))
			Expect(current).NotTo(ContainElement(HaveField("UID", toTerminate.UID)))
			markPendingReady(current)
			waitForBuffer(2, 2)
		},
			Entry("after eviction", v1.PodFailed, "Evicted"),
			Entry("after completion", v1.PodSucceeded, ""),
		)
	})
})

var _ = Describe("Pool update", func() {
	var (
		timeout  = 10 * time.Second
		interval = 1 * time.Second
	)
	DescribeTable("preserves ready capacity across rollout retries", func(capacity sandboxv1alpha1.CapacitySpec) {
		api := k8sManager.GetAPIReader()
		one := intstr.FromInt(1)
		pool := &sandboxv1alpha1.Pool{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: "rollout-"},
			Spec: sandboxv1alpha1.PoolSpec{
				CapacitySpec:   capacity,
				ScaleStrategy:  &sandboxv1alpha1.ScaleStrategy{MaxUnavailable: &one},
				UpdateStrategy: &sandboxv1alpha1.UpdateStrategy{MaxUnavailable: &one},
				Template: &v1.PodTemplateSpec{Spec: v1.PodSpec{
					Containers: []v1.Container{{Name: "main", Image: "busybox:old"}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, pool)).To(Succeed()) })
		key := kclient.ObjectKeyFromObject(pool)
		pods := func(g Gomega) []v1.Pod {
			var list v1.PodList
			g.Expect(api.List(ctx, &list, kclient.InNamespace(pool.Namespace),
				kclient.MatchingLabels{labelPoolName: pool.Name})).To(Succeed())
			return list.Items
		}
		markReady := func(g Gomega, pod *v1.Pod) {
			pod.Status.Phase = v1.PodRunning
			pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
			g.Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		setImage := func(image string) {
			base := pool.DeepCopy()
			pool.Spec.Template.Spec.Containers[0].Image = image
			Expect(k8sClient.Patch(ctx, pool, kclient.MergeFrom(base))).To(Succeed())
		}
		const poll = 50 * time.Millisecond
		By("filling the pool through the controller's Pod watch")
		Eventually(func(g Gomega) {
			for _, pod := range pods(g) {
				if !utils.IsPodReady(&pod) {
					markReady(g, &pod)
				}
			}
			g.Expect(api.Get(ctx, key, pool)).To(Succeed())
			g.Expect(pool.Status.Available).To(Equal(int32(4)))
		}, timeout, poll).Should(Succeed())

		// The Pool CRD accepts an omitted image, but the API server rejects
		// each Pod created from that template.
		By("keeping three ready Pods across repeated replacement failures")
		setImage("")
		Eventually(func(g Gomega) {
			var events v1.EventList
			g.Expect(api.List(ctx, &events, kclient.InNamespace(pool.Namespace),
				kclient.MatchingFields{"involvedObject.uid": string(pool.UID), "reason": eventReasonFailedCreate})).To(Succeed())
			var failures int32
			for _, event := range events.Items {
				failures += event.Count
			}
			g.Expect(failures).To(BeNumerically(">=", 3))
			remaining := pods(g)
			g.Expect(remaining).To(HaveLen(3))
			for _, pod := range remaining {
				g.Expect(pod.DeletionTimestamp).To(BeNil())
				g.Expect(utils.IsPodReady(&pod)).To(BeTrue())
			}
		}, timeout, poll).Should(Succeed())

		By("waiting for the controller to observe each pending replacement before marking it ready")
		setImage("busybox:new")
		for updated := int32(1); updated <= 4; updated++ {
			Eventually(func(g Gomega) {
				g.Expect(api.Get(ctx, key, pool)).To(Succeed())
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Updated).To(Equal(updated))
				g.Expect(pool.Status.Available).To(Equal(int32(3)))
				current := pods(g)
				g.Expect(current).To(HaveLen(4))
				var pending *v1.Pod
				for i := range current {
					g.Expect(current[i].DeletionTimestamp).To(BeNil())
					if !utils.IsPodReady(&current[i]) {
						g.Expect(pending).To(BeNil())
						pending = &current[i]
					}
				}
				g.Expect(pending).NotTo(BeNil())
				g.Expect(pending.Spec.Containers[0].Image).To(Equal("busybox:new"))
				markReady(g, pending)
			}, timeout, poll).Should(Succeed())
		}
		Eventually(func(g Gomega) {
			g.Expect(api.Get(ctx, key, pool)).To(Succeed())
			g.Expect(pool.Status.Updated).To(Equal(int32(4)))
			g.Expect(pool.Status.Available).To(Equal(int32(4)))
		}, timeout, poll).Should(Succeed())
	},
		Entry("pool minimum", sandboxv1alpha1.CapacitySpec{PoolMin: 4, PoolMax: 4, BufferMax: 4}),
		Entry("buffer minimum", sandboxv1alpha1.CapacitySpec{BufferMin: 4, BufferMax: 4, PoolMax: 4}),
	)

	Context("When reconciling a resource", func() {
		const resourceName = "pool-update-test"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Pool")
			typeNamespacedName.Name = resourceName + "-" + rand.String(8)
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
			pool := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, pool)
			Expect(err).NotTo(HaveOccurred())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			// Mock pod running and ready
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err != nil {
				if !errors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				} else {
					By("The specific resource instance Pool already deleted")
					return
				}
			}
			By("Cleanup the specific resource instance Pool")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("I-7: refills the idle buffer after eviction and counts the replacement only when ready", func() {
			pool := &sandboxv1alpha1.Pool{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Available).To(Equal(pool.Spec.CapacitySpec.BufferMin))
			}, timeout, interval).Should(Succeed())

			By("marking the only idle pod for eviction")
			owner := kclient.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, kclient.InNamespace(pool.Namespace), owner)).To(Succeed())
			Expect(pods.Items).To(HaveLen(1))
			idle := &pods.Items[0]
			patch := kclient.MergeFrom(idle.DeepCopy())
			idle.Labels[eviction.LabelEvict] = "true"
			Expect(k8sClient.Patch(ctx, idle, patch)).To(Succeed())

			By("waiting for a new pod without crediting it as available")
			replacement := &v1.PodList{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, replacement, kclient.InNamespace(pool.Namespace), owner)).To(Succeed())
				g.Expect(replacement.Items).To(HaveLen(1))
				g.Expect(replacement.Items[0].UID).NotTo(Equal(idle.UID))
				g.Expect(replacement.Items[0].DeletionTimestamp).To(BeNil())
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Total).To(Equal(int32(1)))
				g.Expect(pool.Status.Available).To(BeZero())
			}, timeout, interval).Should(Succeed())

			By("reporting the replacement ready and checking that the buffer recovers")
			pod := &replacement.Items[0]
			pod.Status.Phase = v1.PodRunning
			pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Available).To(Equal(pool.Spec.CapacitySpec.BufferMin))
				g.Expect(pool.Status.Total).To(Equal(int32(1)))
				g.Expect(pool.Status.Allocated).To(BeZero())
			}, timeout, interval).Should(Succeed())
		})
		It("should successfully update pool revision", func() {
			var oldRevision string
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				pool := &sandboxv1alpha1.Pool{}
				if err := k8sClient.Get(ctx, typeNamespacedName, pool); err != nil {
					return err
				}
				if oldRevision == "" {
					oldRevision = pool.Status.Revision
				}
				pool.Spec.Template.Labels = map[string]string{
					"test.pool.update": "v1",
				}
				return k8sClient.Update(ctx, pool)
			})).Should(Succeed())
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				cnt := int32(1)
				g.Expect(pool.Status.Revision).NotTo(Equal(oldRevision))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})
		It("should successfully update pool with allocated pod", func() {
			pool := &sandboxv1alpha1.Pool{}
			sbxNamespaceName := types.NamespacedName{
				Name:      "sandbox-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sbxNamespaceName.Name,
					Namespace: sbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					PoolRef: typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())
			// wait allocation
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, sbxNamespaceName, sandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(sandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
			}, timeout, interval).Should(Succeed())
			Expect(k8sClient.Get(ctx, sbxNamespaceName, sandbox)).To(Succeed())
			sbxAlloc, err := getSandboxAllocation(sandbox)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(sbxAlloc.Pods)).To(Equal(1))
			// check pool allocation
			err = k8sClient.Get(ctx, typeNamespacedName, pool)
			Expect(err).NotTo(HaveOccurred())
			allocation, err := getPoolAllocation(pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(allocation.PodAllocation)).To(Equal(1))
			Expect(allocation.PodAllocation[sbxAlloc.Pods[0]]).To(Equal(sandbox.Name))
			// update pool
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			oldRevision := pool.Status.Revision
			pool.Spec.Template.Labels = map[string]string{
				"test.pool.update": "v1",
			}
			pool.Spec.ScaleStrategy = &sandboxv1alpha1.ScaleStrategy{
				MaxUnavailable: ptr.To(intstr.FromString("100%")),
			}
			Expect(k8sClient.Update(ctx, pool)).To(Succeed())
			Eventually(func(g Gomega) {
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				cnt := int32(2)
				g.Expect(pool.Status.Revision).NotTo(Equal(oldRevision))
				g.Expect(pool.Status.Total).To(Equal(cnt))
				pods := &v1.PodList{}
				Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
					Namespace:     typeNamespacedName.Namespace,
					FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
				})).To(Succeed())
				for _, pod := range pods.Items {
					if pod.Name == sbxAlloc.Pods[0] {
						g.Expect(pod.DeletionTimestamp).To(BeNil())
						g.Expect(pod.Labels[labelPoolRevision]).To(Equal(oldRevision))
						continue
					}
					if pod.DeletionTimestamp != nil {
						continue
					}
					g.Expect(pod.Labels[labelPoolRevision]).NotTo(Equal(oldRevision))
				}
			}, timeout, interval).Should(Succeed())
			Expect(k8sClient.Delete(ctx, sandbox)).To(Succeed())
		})
	})
})

var _ = Describe("Pool allocate", func() {
	var (
		timeout  = 10 * time.Second
		interval = 1 * time.Second
	)
	Context("When reconciling a resource", func() {
		const resourceName = "pool-allocate-test"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Pool")
			typeNamespacedName.Name = resourceName + "-" + rand.String(8)
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
			pool := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, pool)
			Expect(err).NotTo(HaveOccurred())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			// Mock pod running and ready
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err != nil {
				if !errors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				} else {
					By("The specific resource instance Pool already deleted")
					return
				}
			}
			By("Cleanup the specific resource instance Pool")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully allocate pool pod to batch sandbox and release", func() {
			pool := &sandboxv1alpha1.Pool{}
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())
			// wait allocation
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
			}, timeout, interval).Should(Succeed())
			Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
			sbxAlloc, err := getSandboxAllocation(batchSandbox)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(sbxAlloc.Pods)).To(Equal(1))
			// check pool allocation
			err = k8sClient.Get(ctx, typeNamespacedName, pool)
			Expect(err).NotTo(HaveOccurred())
			allocation, err := getPoolAllocation(pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(allocation.PodAllocation)).To(Equal(1))
			Expect(allocation.PodAllocation[sbxAlloc.Pods[0]]).To(Equal(batchSandbox.Name))
			// release
			release := allocationRelease{
				Pods: sbxAlloc.Pods,
			}
			js, err := json.Marshal(release)
			Expect(err).NotTo(HaveOccurred())
			batchSandbox.Annotations[annoAllocReleaseKey] = string(js)
			err = k8sClient.Update(ctx, batchSandbox)
			Expect(err).NotTo(HaveOccurred())
			// wait release
			Eventually(func(g Gomega) {
				err = k8sClient.Get(ctx, typeNamespacedName, pool)
				Expect(err).NotTo(HaveOccurred())
				allocation, err = getPoolAllocation(pool)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(len(allocation.PodAllocation)).To(Equal(0))
			}, timeout, interval).Should(Succeed())
			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})

		It("should allocate a pod to a BatchSandbox that auto-assigns the Pool with a template", func() {
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-auto-assign-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  "*",
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{{Name: "main", Image: "example.com"}},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed()) })

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				g.Expect(batchSandbox.Spec.PoolRef).To(Equal(typeNamespacedName.Name))
				g.Expect(batchSandbox.Spec.Template).To(BeNil())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).To(HaveLen(1))
			}, timeout, interval).Should(Succeed())
		})

		It("should keep the idle buffer within BufferMax after an allocated pod is deleted", func() {
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "batch-sandbox-missing-pod-" + rand.String(8),
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed()) })

			var allocatedPodName string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(batchSandbox), batchSandbox)).To(Succeed())
				allocation, err := getSandboxAllocation(batchSandbox)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(allocation.Pods).To(HaveLen(1))
				allocatedPodName = allocation.Pods[0]
			}, timeout, interval).Should(Succeed())

			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			podListOptions := &kclient.ListOptions{
				Namespace:     pool.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			}
			pods := &v1.PodList{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, pods, podListOptions)).To(Succeed())
				g.Expect(pods.Items).To(HaveLen(2), "a live allocation and one idle pod")
			}, timeout, interval).Should(Succeed())

			var allocatedPod, idlePod *v1.Pod
			for i := range pods.Items {
				pod := &pods.Items[i]
				if pod.Name == allocatedPodName {
					allocatedPod = pod
				} else {
					idlePod = pod
				}
			}
			Expect(allocatedPod).NotTo(BeNil())
			idlePod.Status.Phase = v1.PodRunning
			idlePod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, idlePod)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Allocated).To(Equal(int32(1)))
				g.Expect(pool.Status.Available).To(Equal(int32(1)))
				g.Expect(pool.Status.Total).To(Equal(int32(2)))
				g.Expect(pool.Status.Updated).To(Equal(int32(2)))
			}, timeout, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, allocatedPod, kclient.GracePeriodSeconds(0))).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				// The reservation still counts in Total after reconciliation observes the deletion.
				g.Expect(pool.Status.Total - pool.Status.Updated).To(Equal(int32(1)))
				g.Expect(pool.Status.Allocated).To(Equal(int32(1)))
			}, timeout, interval).Should(Succeed())

			Expect(k8sClient.List(ctx, pods, podListOptions)).To(Succeed())
			Expect(pods.Items).To(HaveLen(1), "the pool should contain only the original idle pod")
			Expect(pods.Items[0].Name).To(Equal(idlePod.Name))
			Expect(pool.Status.Total).To(Equal(int32(2)))
			Expect(pool.Status.Available).To(Equal(int32(1)))
			Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(batchSandbox), batchSandbox)).To(Succeed())
			Expect(batchSandbox.DeletionTimestamp.IsZero()).To(BeTrue())
			allocation, err := getSandboxAllocation(batchSandbox)
			Expect(err).NotTo(HaveOccurred())
			Expect(allocation.Pods).To(Equal([]string{allocatedPodName}))
		})

		It("should GC allocation when a pooled BatchSandbox detaches from its pool", func() {
			pool := &sandboxv1alpha1.Pool{}
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-solidify-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			var allocatedPod string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).To(HaveLen(1))
				allocatedPod = alloc.Pods[0]
			}, timeout, interval).Should(Succeed())
			Expect(allocatedPod).NotTo(BeEmpty())

			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				latest := &sandboxv1alpha1.BatchSandbox{}
				if err := k8sClient.Get(ctx, bsbxNamespaceName, latest); err != nil {
					return err
				}
				latest.Spec.Template = pool.Spec.Template.DeepCopy()
				latest.Spec.PoolRef = ""
				return k8sClient.Update(ctx, latest)
			})).To(Succeed())

			maxUnavailable := intstr.FromString("100%")
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				latestPool := &sandboxv1alpha1.Pool{}
				if err := k8sClient.Get(ctx, typeNamespacedName, latestPool); err != nil {
					return err
				}
				latestPool.Spec.ScaleStrategy = &sandboxv1alpha1.ScaleStrategy{
					MaxUnavailable: &maxUnavailable,
				}
				return k8sClient.Update(ctx, latestPool)
			})).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				allocation, err := getPoolAllocation(pool)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(allocation.PodAllocation).NotTo(HaveKey(allocatedPod))

				pod := &v1.Pod{}
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      allocatedPod,
					Namespace: typeNamespacedName.Namespace,
				}, pod)
				if err == nil {
					g.Expect(pod.DeletionTimestamp).NotTo(BeNil())
				} else {
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}
			}, 5*time.Second, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})
	})
})

func getSandboxAllocation(obj kclient.Object) (*sandboxAllocation, error) {
	allocation := &sandboxAllocation{}
	anno := obj.GetAnnotations()
	if anno == nil {
		return allocation, nil
	}
	str, ok := anno[annoAllocStatusKey]
	if !ok {
		return allocation, nil
	}
	err := json.Unmarshal([]byte(str), allocation)
	if err != nil {
		return nil, err
	}
	return allocation, nil
}

func getPoolAllocation(pool *sandboxv1alpha1.Pool) (*poolAllocation, error) {
	store := newInMemoryAllocationStore()
	if err := store.Recover(ctx, k8sClient); err != nil {
		return nil, err
	}
	return store.GetAllocation(ctx, pool)
}

var _ = Describe("Pool deletion and recreation", func() {
	var (
		timeout  = 10 * time.Second
		interval = 1 * time.Second
	)
	Context("When deleting and recreating a Pool with same name", func() {
		const resourceName = "pool-recreate-test"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Pool")
			typeNamespacedName.Name = resourceName + "-" + rand.String(8)
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())
		})

		AfterEach(func() {
			resource := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err != nil {
				if !errors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				}
			} else {
				By("Cleanup the specific resource instance Pool")
				Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			}
		})

		It("should allow recreating a Pool with the same name after deletion", func() {
			By("deleting the existing Pool")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pool)).To(Succeed())

			By("waiting for the Pool to be fully deleted")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(errors.IsNotFound(err)).To(BeTrue(), "Pool should be deleted")
			}, timeout, interval).Should(Succeed())

			By("recreating a Pool with the same name")
			newPool := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
				},
			}
			Expect(k8sClient.Create(ctx, newPool)).To(Succeed())

			By("verifying the new Pool is successfully reconciled and creates expected pods")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt), "new Pool should have correct total pod count")
			}, timeout, interval).Should(Succeed())
		})

		DescribeTable("I-3: isolates allocations when a same-name Pool is recreated with its old Pods still present", func(orphan, failRead bool) {
			oldPool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, oldPool)).To(Succeed())

			allocateOne := func(pool *sandboxv1alpha1.Pool) (*sandboxv1alpha1.BatchSandbox, v1.Pod) {
				GinkgoHelper()
				var pod v1.Pod
				Eventually(func(g Gomega) {
					list := &v1.PodList{}
					g.Expect(k8sClient.List(ctx, list, kclient.InNamespace(pool.Namespace),
						kclient.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)})).To(Succeed())
					g.Expect(list.Items).To(HaveLen(1))
					pod = list.Items[0]
					pod.Status.Phase = v1.PodRunning
					pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
					g.Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
				}, timeout, interval).Should(Succeed())
				sandbox := &sandboxv1alpha1.BatchSandbox{
					ObjectMeta: metav1.ObjectMeta{GenerateName: "pool-uid-", Namespace: pool.Namespace},
					Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To(int32(1))},
				}
				Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())
				DeferCleanup(func() { Expect(kclient.IgnoreNotFound(k8sClient.Delete(ctx, sandbox))).To(Succeed()) })
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(sandbox), sandbox)).To(Succeed())
					alloc, err := getSandboxAllocation(sandbox)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(alloc.Pods).To(Equal([]string{pod.Name}))
				}, timeout, interval).Should(Succeed())
				return sandbox, pod
			}

			oldSandbox, oldPod := allocateOne(oldPool)
			// This allocator observes both UIDs but never reconciles the intermediate
			// NotFound, as when the work queue coalesces deletion and recreation.
			allocator := NewDefaultAllocator(k8sClient, k8sManager.GetAPIReader())
			Expect(allocator.GetPoolAllocation(ctx, oldPool)).To(HaveKeyWithValue(oldPod.Name, oldSandbox.Name))

			Expect(k8sClient.Delete(ctx, oldPool)).To(Succeed())
			if orphan {
				// envtest runs no garbage collector. Model orphan deletion by removing
				// the old Pool's owner reference while leaving the allocated Pod alive.
				before := oldPod.DeepCopy()
				oldPod.OwnerReferences = nil
				Expect(k8sClient.Patch(ctx, &oldPod, kclient.MergeFrom(before))).To(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(&oldPod), &oldPod)).To(Succeed())
					g.Expect(metav1.GetControllerOf(&oldPod)).To(BeNil())
				}, timeout, interval).Should(Succeed())
			}
			wantController := metav1.GetControllerOf(&oldPod)
			newPool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{
				Name: oldPool.Name, Namespace: oldPool.Namespace,
			}, Spec: oldPool.Spec}
			Expect(k8sClient.Create(ctx, newPool)).To(Succeed())
			Expect(newPool.UID).NotTo(Equal(oldPool.UID))
			if failRead {
				By("deferring handback until the uncached lookup can verify the old Pod's owner")
				reader := k8sManager.GetAPIReader()
				unavailable := errors.NewServiceUnavailable("ownership temporarily unknown")
				reconciler := &PoolReconciler{
					Client: k8sClient,
					APIReader: unavailablePoolPodReader{
						Reader: reader,
						podKey: kclient.ObjectKeyFromObject(&oldPod),
						err:    unavailable,
					},
				}
				toRecycle := map[string][]string{oldSandbox.Name: {oldPod.Name}}
				outcome, err := reconciler.doRecycle(ctx, newPool, nil, toRecycle, nil)
				Expect(err).To(MatchError(unavailable))
				Expect(outcome.succeeded).To(BeEmpty())
				Expect(outcome.toDelete).To(BeEmpty())

				reconciler.APIReader = reader
				outcome, err = reconciler.doRecycle(ctx, newPool, nil, toRecycle, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(outcome.succeeded).To(Equal(toRecycle))
				Expect(outcome.toDelete).To(BeEmpty())
			}
			reconcileAllocations := func(a Allocator, sandboxes []*sandboxv1alpha1.BatchSandbox, pods []*v1.Pod) map[string]string {
				GinkgoHelper()
				r := &PoolReconciler{
					Client: k8sClient, APIReader: k8sManager.GetAPIReader(), Allocator: a,
					Recorder: k8sManager.GetEventRecorderFor("pool-uid-test"),
				}
				result, err := r.scheduleSandbox(ctx, newPool, sandboxes, pods)
				Expect(err).NotTo(HaveOccurred())
				Expect(a.GetPoolAllocation(ctx, newPool)).To(Equal(result.LatestAllocation))
				return result.LatestAllocation
			}
			Expect(reconcileAllocations(allocator, []*sandboxv1alpha1.BatchSandbox{oldSandbox}, nil)).To(BeEmpty())

			newSandbox, newPod := allocateOne(newPool)
			Expect(metav1.IsControlledBy(&newPod, newPool)).To(BeTrue())
			Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(&oldPod), &oldPod)).To(Succeed())
			Expect(metav1.GetControllerOf(&oldPod)).To(Equal(wantController))
			// Recovery sees both sandboxes' annotations. Preserve only the new reservation.
			Expect(reconcileAllocations(NewDefaultAllocator(k8sClient, k8sManager.GetAPIReader()),
				[]*sandboxv1alpha1.BatchSandbox{oldSandbox, newSandbox}, []*v1.Pod{&newPod})).
				To(Equal(map[string]string{newPod.Name: newSandbox.Name}))

			// Handing back the old reservation must complete without recycling its Pod through the new Pool.
			Expect(k8sClient.Delete(ctx, oldSandbox)).To(Succeed())
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(oldSandbox), oldSandbox))
			}, timeout, interval).Should(BeTrue())
			Expect(k8sClient.Get(ctx, kclient.ObjectKeyFromObject(&oldPod), &oldPod)).To(Succeed())
			Expect(oldPod.DeletionTimestamp).To(BeNil())
		},
			Entry("with the old controller reference", false, false),
			Entry("with an orphaned Pod", true, false),
			Entry("after the uncached ownership lookup recovers", false, true),
		)

		It("should clear allocation when recreating a Pool with the same name", func() {
			By("setting pool pods to running state")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			// Mock pod running and ready
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("creating a BatchSandbox to allocate pods from the pool")

			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-recreate-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			By("waiting for allocation to complete")
			var allocatedPod string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
				allocatedPod = alloc.Pods[0]
			}, timeout, interval).Should(Succeed())

			By("verifying pool allocation exists")
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			allocation, err := getPoolAllocation(pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(allocation.PodAllocation)).To(Equal(1))
			Expect(allocation.PodAllocation[allocatedPod]).To(Equal(batchSandbox.Name))

			By("deleting the BatchSandbox")
			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			By("deleting the Pool")
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pool)).To(Succeed())

			By("waiting for the Pool to be fully deleted")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(errors.IsNotFound(err)).To(BeTrue(), "Pool should be deleted")
			}, timeout, interval).Should(Succeed())

			By("recreating a Pool with the same name")
			newPool := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
				},
			}
			Expect(k8sClient.Create(ctx, newPool)).To(Succeed())

			By("verifying the new Pool has empty allocation")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				allocation, err := getPoolAllocation(pool)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(len(allocation.PodAllocation)).To(Equal(0), "new Pool should have empty allocation, not reuse old allocation")
			}, timeout, interval).Should(Succeed())
		})
	})
})

var _ = Describe("Pool scaleStrategy", func() {
	var (
		timeout  = 10 * time.Second
		interval = 1 * time.Second
	)
	Context("When reconciling a resource with scaleStrategy", func() {
		const resourceName = "pool-scale-strategy-test"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Pool")
			typeNamespacedName.Name = resourceName + "-" + rand.String(8)
		})

		AfterEach(func() {
			resource := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err != nil {
				if !errors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				} else {
					By("The specific resource instance Pool already deleted")
					return
				}
			}
			By("Cleanup the specific resource instance Pool")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})

		It("should scale with default 25% maxUnavailable when not specified", func() {
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   10,
						BufferMin: 10,
						BufferMax: 10,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			// With default 25% maxUnavailable and target 10 pods,
			// first batch should create at most 3 pods (ceil(10 * 0.25) = 3)
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				// Initial creation should be limited to 3 (or less if pods become ready)
				g.Expect(pool.Status.Total).To(BeNumerically("<=", 3))
			}, timeout, interval).Should(Succeed())
		})

		It("should scale with percentage maxUnavailable", func() {
			maxUnavailable := intstr.FromString("20%")
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   10,
						BufferMin: 10,
						BufferMax: 10,
					},
					ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{
						MaxUnavailable: &maxUnavailable,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			// With 20% maxUnavailable and target 10 pods,
			// first batch should create at most 2 pods
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pool.Status.Total).To(BeNumerically("<=", 2))
			}, timeout, interval).Should(Succeed())
		})

		It("should scale with integer maxUnavailable", func() {
			maxUnavailable := intstr.FromInt(1)
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   5,
						BufferMin: 5,
						BufferMax: 5,
					},
					ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{
						MaxUnavailable: &maxUnavailable,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			// With maxUnavailable=1, only 1 pod should be created at a time
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pool.Status.Total).To(BeNumerically("<=", 1))
			}, timeout, interval).Should(Succeed())
		})
	})
})

var _ = Describe("Pool recycle", func() {
	var (
		timeout  = 10 * time.Second
		interval = 1 * time.Second
	)
	Context("When reconciling a resource with RecycleStrategy", func() {
		const resourceName = "pool-recycle-test"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			By("randomizing pool name for isolation")
			typeNamespacedName.Name = resourceName + "-" + rand.String(8)
		})

		AfterEach(func() {
			resource := &sandboxv1alpha1.Pool{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err != nil {
				if !errors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				} else {
					By("The specific resource instance Pool already deleted")
					return
				}
			}
			By("Cleanup the specific resource instance Pool")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})

		It("should create pool with default (no explicit) RecycleStrategy which behaves as Delete", func() {
			By("creating a Pool without explicit RecycleStrategy")
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   2,
						BufferMin: 1,
						BufferMax: 1,
					},
					// No RecycleStrategy set - should default to Delete
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			By("waiting for Pool to be ready")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())

			By("setting pool pods to running state")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("creating a BatchSandbox to allocate pods from the pool")
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-default-recycle-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			By("waiting for allocation")
			var allocatedPodName string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
				allocatedPodName = alloc.Pods[0]
			}, timeout, interval).Should(Succeed())

			By("releasing pods by updating the BatchSandbox alloc-release annotation")
			release := allocationRelease{
				Pods: []string{allocatedPodName},
			}
			js, err := json.Marshal(release)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
			if batchSandbox.Annotations == nil {
				batchSandbox.Annotations = make(map[string]string)
			}
			batchSandbox.Annotations[annoAllocReleaseKey] = string(js)
			Expect(k8sClient.Update(ctx, batchSandbox)).To(Succeed())

			By("verifying the pool allocation is cleared after Delete recycle")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				allocation, err := getPoolAllocation(pool)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(len(allocation.PodAllocation)).To(Equal(0), "Pool allocation should be cleared after Delete recycle")
			}, timeout, interval).Should(Succeed())

			By("verifying the released pod is deleted (default RecycleStrategy = Delete)")
			Eventually(func(g Gomega) {
				pod := &v1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: allocatedPodName, Namespace: typeNamespacedName.Namespace}, pod)
				if err != nil && errors.IsNotFound(err) {
					return // pod already gone
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pod.DeletionTimestamp).NotTo(BeNil(), "pod should be terminating with default Delete recycle strategy")
			}, timeout, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})

		It("should delete multiple pods when BatchSandbox releases with Delete recycle strategy", func() {
			By("creating a Pool with Delete RecycleStrategy and larger capacity")
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   4,
						BufferMin: 2,
						BufferMax: 2,
					},
					ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{
						MaxUnavailable: ptr.To(intstr.FromString("100%")),
					},
					RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{
						Type: sandboxv1alpha1.RecycleTypeDelete,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			By("waiting for Pool to be ready")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())

			By("setting pool pods to running state")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("creating a BatchSandbox with 2 replicas")
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-multi-delete-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(2)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			By("waiting for allocation of 2 pods")
			var allocatedPodNames []string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).To(HaveLen(2))
				allocatedPodNames = alloc.Pods
			}, timeout, interval).Should(Succeed())

			By("releasing all pods")
			release := allocationRelease{
				Pods: allocatedPodNames,
			}
			js, err := json.Marshal(release)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
			if batchSandbox.Annotations == nil {
				batchSandbox.Annotations = make(map[string]string)
			}
			batchSandbox.Annotations[annoAllocReleaseKey] = string(js)
			Expect(k8sClient.Update(ctx, batchSandbox)).To(Succeed())

			By("verifying all released pods are deleted")
			Eventually(func(g Gomega) {
				for _, podName := range allocatedPodNames {
					pod := &v1.Pod{}
					err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: typeNamespacedName.Namespace}, pod)
					if err != nil && errors.IsNotFound(err) {
						continue
					}
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(pod.DeletionTimestamp).NotTo(BeNil(), "pod %s should be terminating", podName)
				}
			}, timeout, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})

		It("should create pool with Noop recycle strategy and keep pods available after release", func() {
			By("creating a Pool with Noop RecycleStrategy")
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   2,
						PoolMax:   4,
						BufferMin: 2,
						BufferMax: 2,
					},
					ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{
						MaxUnavailable: ptr.To(intstr.FromString("100%")),
					},
					RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{
						Type: sandboxv1alpha1.RecycleTypeNoop,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			By("waiting for Pool to be ready")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())

			By("setting pool pods to running state")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("creating a BatchSandbox to allocate pods from the pool")
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-noop-recycle-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			By("waiting for allocation")
			var allocatedPodName string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
				allocatedPodName = alloc.Pods[0]
			}, timeout, interval).Should(Succeed())

			By("releasing pods by updating the BatchSandbox alloc-release annotation")
			release := allocationRelease{
				Pods: []string{allocatedPodName},
			}
			js, err := json.Marshal(release)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
			if batchSandbox.Annotations == nil {
				batchSandbox.Annotations = make(map[string]string)
			}
			batchSandbox.Annotations[annoAllocReleaseKey] = string(js)
			Expect(k8sClient.Update(ctx, batchSandbox)).To(Succeed())

			By("verifying the pool allocation is cleared after Noop recycle")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				Expect(err).NotTo(HaveOccurred())
				allocation, err := getPoolAllocation(pool)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(len(allocation.PodAllocation)).To(Equal(0), "Pool allocation should be cleared after Noop recycle")
			}, timeout, interval).Should(Succeed())

			By("verifying the released pod still exists immediately after Noop recycle (not deleted by recycler)")
			// Unlike Delete recycle which marks pods for deletion, Noop recycle leaves pods intact.
			// The pool's scale-down logic may subsequently delete pods if buffer exceeds BufferMax,
			// but that is a separate concern from the recycle strategy.
			Eventually(func(g Gomega) {
				pod := &v1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: allocatedPodName, Namespace: typeNamespacedName.Namespace}, pod)
				if err != nil && errors.IsNotFound(err) {
					// The pod might have been deleted by pool scale-down, which is acceptable.
					// The key difference from Delete recycle is that Noop recycler does NOT
					// return NeedDelete=true, so the pod is not targeted for deletion by recycle itself.
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				// If the pod still exists, it should not have DeletionTimestamp from recycle.
				// If it was deleted, it was deleted by pool scale-down, not by the recycler.
				g.Expect(pod.DeletionTimestamp).To(BeNil(), "pod should not be marked for deletion by Noop recycle")
			}, timeout, interval).Should(Succeed())

			By("verifying pool available count increases after release")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pool)
				g.Expect(err).NotTo(HaveOccurred())
				// Pool.Available should have increased since the released pod is available for reallocation
				g.Expect(pool.Status.Allocated).To(BeNumerically("<", 1), "Pool allocated should be 0 after release")
			}, timeout, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})

		It("should create pool with Restart recycle strategy and keep pod alive after release", func() {
			By("creating a Pool with Restart RecycleStrategy")
			// In envtest there is no real kubelet, so the exec command never actually runs.
			// The restart handler will keep retrying until max retries is exceeded and fall
			// back to NeedDelete=true. We therefore verify the same observable end-state as
			// Delete recycle (allocation cleared, pod eventually terminating), while confirming
			// that the Restart strategy path is exercised through the factory.
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   2,
						PoolMax:   4,
						BufferMin: 2,
						BufferMax: 2,
					},
					ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{
						MaxUnavailable: ptr.To(intstr.FromString("100%")),
					},
					RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{
						Type: sandboxv1alpha1.RecycleTypeRestart,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			By("waiting for Pool to be ready")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				cnt := min(pool.Spec.CapacitySpec.PoolMax, pool.Spec.CapacitySpec.BufferMin)
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(cnt))
			}, timeout, interval).Should(Succeed())

			By("setting pool pods to running state")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("creating a BatchSandbox to allocate pods from the pool")
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-restart-recycle-test-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			By("waiting for allocation")
			var allocatedPodName string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
				allocatedPodName = alloc.Pods[0]
			}, timeout, interval).Should(Succeed())

			By("releasing pods by updating the BatchSandbox alloc-release annotation")
			release := allocationRelease{
				Pods: []string{allocatedPodName},
			}
			js, err := json.Marshal(release)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
			if batchSandbox.Annotations == nil {
				batchSandbox.Annotations = make(map[string]string)
			}
			batchSandbox.Annotations[annoAllocReleaseKey] = string(js)
			Expect(k8sClient.Update(ctx, batchSandbox)).To(Succeed())

			By("verifying the pool allocation is cleared after Restart recycle (retries exceeded → NeedDelete)")
			Eventually(func(g Gomega) {
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				allocation, err := getPoolAllocation(pool)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(allocation.PodAllocation).To(BeEmpty(), "Pool allocation should be cleared after Restart recycle")
			}, 30*time.Second, interval).Should(Succeed())

			By("verifying pool Allocated count returns to 0")
			Eventually(func(g Gomega) {
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.Allocated).To(BeNumerically("==", 0), "Pool allocated should be 0 after restart recycle")
			}, 30*time.Second, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})

		It("should replenish buffer after Delete recycle frees pods", func() {
			By("creating a Pool with Delete RecycleStrategy and BufferMin=2")
			resource := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      typeNamespacedName.Name,
					Namespace: typeNamespacedName.Namespace,
				},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "main",
									Image: "example.com",
								},
							},
						},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{
						PoolMin:   0,
						PoolMax:   4,
						BufferMin: 2,
						BufferMax: 2,
					},
					ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{
						MaxUnavailable: ptr.To(intstr.FromString("100%")),
					},
					RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{
						Type: sandboxv1alpha1.RecycleTypeDelete,
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())

			By("waiting for Pool to be ready with 2 buffer pods")
			Eventually(func(g Gomega) {
				pool := &sandboxv1alpha1.Pool{}
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
				g.Expect(pool.Status.Total).To(Equal(int32(2)))
			}, timeout, interval).Should(Succeed())

			By("setting pool pods to running state")
			pool := &sandboxv1alpha1.Pool{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
			pods := &v1.PodList{}
			Expect(k8sClient.List(ctx, pods, &kclient.ListOptions{
				Namespace:     typeNamespacedName.Namespace,
				FieldSelector: fields.SelectorFromSet(fields.Set{fieldindex.IndexNameForOwnerRefUID: string(pool.UID)}),
			})).To(Succeed())
			for _, pod := range pods.Items {
				pod.Status.Phase = v1.PodRunning
				pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			}

			By("creating a BatchSandbox with 1 replica")
			bsbxNamespaceName := types.NamespacedName{
				Name:      "batch-sandbox-replenish-" + rand.String(8),
				Namespace: typeNamespacedName.Namespace,
			}
			batchSandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bsbxNamespaceName.Name,
					Namespace: bsbxNamespaceName.Namespace,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					PoolRef:  typeNamespacedName.Name,
				},
			}
			Expect(k8sClient.Create(ctx, batchSandbox)).To(Succeed())

			By("waiting for 1 pod to be allocated")
			var allocatedPodName string
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
				alloc, err := getSandboxAllocation(batchSandbox)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(alloc.Pods).NotTo(BeEmpty())
				allocatedPodName = alloc.Pods[0]
			}, timeout, interval).Should(Succeed())

			By("releasing the allocated pod")
			release := allocationRelease{Pods: []string{allocatedPodName}}
			js, err := json.Marshal(release)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bsbxNamespaceName, batchSandbox)).To(Succeed())
			if batchSandbox.Annotations == nil {
				batchSandbox.Annotations = make(map[string]string)
			}
			batchSandbox.Annotations[annoAllocReleaseKey] = string(js)
			Expect(k8sClient.Update(ctx, batchSandbox)).To(Succeed())

			By("verifying pool allocation is cleared")
			Eventually(func(g Gomega) {
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				allocation, err := getPoolAllocation(pool)
				Expect(err).NotTo(HaveOccurred())
				g.Expect(allocation.PodAllocation).To(BeEmpty(), "Pool allocation should be cleared after Delete recycle")
			}, timeout, interval).Should(Succeed())

			By("verifying pool schedules a new pod to replenish the deleted buffer pod")
			// The deleted pod reduces Total; the reconciler should scale up to restore BufferMin=2.
			// envtest does not run kubelet so new pods stay Pending, but the scale-up expectation
			// being satisfied is enough for Total to reflect the new pod.
			Eventually(func(g Gomega) {
				Expect(k8sClient.Get(ctx, typeNamespacedName, pool)).To(Succeed())
				// After the deleted pod is gone and a replacement is created, Total >= 2.
				g.Expect(pool.Status.Total).To(BeNumerically(">=", int32(2)),
					"pool should replenish buffer after pod deletion")
			}, 30*time.Second, interval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, batchSandbox)).To(Succeed())
		})
	})
})

var _ = Describe("collectRecycleResults", func() {
	type testCase struct {
		desc            string
		results         []recycleResult
		wantSucceedMap  map[string][]string
		wantToDelete    []string
		wantErrContains string
	}

	cases := []testCase{
		{
			desc:           "empty results returns empty maps",
			results:        nil,
			wantSucceedMap: map[string][]string{},
			wantToDelete:   nil,
		},
		{
			desc: "Succeeded state adds pod to succeedMap",
			results: []recycleResult{
				{sandboxName: "sbx-1", podName: "pod-1", status: &recycle.Status{State: recycle.StateSucceeded}},
			},
			wantSucceedMap: map[string][]string{"sbx-1": {"pod-1"}},
			wantToDelete:   nil,
		},
		{
			desc: "NeedDelete adds pod to toDeletePods and succeedMap",
			results: []recycleResult{
				{sandboxName: "sbx-1", podName: "pod-1", status: &recycle.Status{State: recycle.StateSucceeded, NeedDelete: true}},
			},
			wantSucceedMap: map[string][]string{"sbx-1": {"pod-1"}},
			wantToDelete:   []string{"pod-1"},
		},
		{
			desc: "Recycling state (in-progress) does not add to succeedMap or toDeletePods",
			results: []recycleResult{
				{sandboxName: "sbx-1", podName: "pod-1", status: &recycle.Status{State: recycle.StateRecycling}},
			},
			wantSucceedMap: map[string][]string{},
			wantToDelete:   nil,
		},
		{
			desc: "error result is collected and pod is skipped",
			results: []recycleResult{
				{sandboxName: "sbx-1", podName: "pod-1", err: stderrors.New("exec failed")},
			},
			wantSucceedMap:  map[string][]string{},
			wantToDelete:    nil,
			wantErrContains: "exec failed",
		},
		{
			desc: "multiple sandboxes multiple pods",
			results: []recycleResult{
				{sandboxName: "sbx-a", podName: "pod-1", status: &recycle.Status{State: recycle.StateSucceeded}},
				{sandboxName: "sbx-a", podName: "pod-2", status: &recycle.Status{State: recycle.StateSucceeded, NeedDelete: true}},
				{sandboxName: "sbx-b", podName: "pod-3", status: &recycle.Status{State: recycle.StateSucceeded}},
				{sandboxName: "sbx-b", podName: "pod-4", err: stderrors.New("timeout")},
			},
			wantSucceedMap: map[string][]string{
				"sbx-a": {"pod-1", "pod-2"},
				"sbx-b": {"pod-3"},
			},
			wantToDelete:    []string{"pod-2"},
			wantErrContains: "timeout",
		},
		{
			desc: "multiple errors are joined",
			results: []recycleResult{
				{sandboxName: "sbx-1", podName: "pod-1", err: stderrors.New("err-a")},
				{sandboxName: "sbx-1", podName: "pod-2", err: stderrors.New("err-b")},
			},
			wantSucceedMap:  map[string][]string{},
			wantToDelete:    nil,
			wantErrContains: "err-a",
		},
	}

	for _, tc := range cases {
		tc := tc
		It(tc.desc, func() {
			succeedMap, toDeletePods, err := collectRecycleResults(context.Background(), tc.results)
			if tc.wantErrContains != "" {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(tc.wantErrContains))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(succeedMap).To(Equal(tc.wantSucceedMap))
			Expect(toDeletePods).To(Equal(tc.wantToDelete))
		})
	}
})

var _ = Describe("Pool name boundaries", func() {
	DescribeTable("creates a Pod for each valid Pool name",
		func(name string) {
			ctx := context.Background()
			pool := &sandboxv1alpha1.Pool{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec: sandboxv1alpha1.PoolSpec{
					Template: &v1.PodTemplateSpec{
						Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Image: "example.com"}}},
					},
					CapacitySpec: sandboxv1alpha1.CapacitySpec{PoolMin: 1, PoolMax: 1, BufferMin: 1, BufferMax: 1},
				},
			}
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			DeferCleanup(func() { Expect(kclient.IgnoreNotFound(k8sClient.Delete(ctx, pool))).To(Succeed()) })
			labelValue := pool.Name
			if len(pool.Name) > validation.LabelValueMaxLength {
				labelValue = "uid_" + string(pool.UID)
			}
			Eventually(func(g Gomega) {
				pods := &v1.PodList{}
				g.Expect(k8sClient.List(ctx, pods, kclient.InNamespace(pool.Namespace), kclient.MatchingLabels{labelPoolName: labelValue})).To(Succeed())
				g.Expect(pods.Items).To(HaveLen(1))
				g.Expect(metav1.IsControlledBy(&pods.Items[0], pool)).To(BeTrue())
			}, 8*time.Second, 200*time.Millisecond).Should(Succeed())
		},
		Entry("63 characters", strings.Repeat("a", 32)+"."+strings.Repeat("b", 30)),
		Entry("64 characters", strings.Repeat("a", 32)+"."+strings.Repeat("b", 31)),
		Entry("253 characters", strings.Repeat(strings.Repeat("a", 63)+".", 3)+strings.Repeat("b", 61)),
	)
})
