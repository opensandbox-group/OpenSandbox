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
	"fmt"
	"net"
	"syscall"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

var _ = Describe("Snapshot source recovery", func() {
	It("finishes when the recovery Job reports FailureTarget before Failed", func() {
		api, err := client.New(cfg, client.Options{Scheme: k8sManager.GetScheme()})
		Expect(err).NotTo(HaveOccurred())
		r := &SandboxSnapshotReconciler{
			Client: api, APIReader: k8sManager.GetAPIReader(),
			Scheme: api.Scheme(), Recorder: record.NewFakeRecorder(10),
		}
		snapshot := &sandboxv1alpha1.SandboxSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "source-recovery-", Namespace: "default",
				Finalizers: []string{sandboxSnapshotFinalizer},
			},
			Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "source"},
		}
		Expect(api.Create(ctx, snapshot)).To(Succeed())
		key := client.ObjectKeyFromObject(snapshot)
		snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:              sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			ObservedGeneration: snapshot.Generation,
			SourcePodName:      "source-pod", SourceNodeName: "source-node",
			Containers: []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "app"}},
		}
		Expect(api.Status().Update(ctx, snapshot)).To(Succeed())

		commit := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: r.getJobName(snapshot), Namespace: snapshot.Namespace},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name: commitJobContainerName, Image: "example.test/committer:test",
					Env: []corev1.EnvVar{{Name: "SOURCE_POD_UID", Value: "original-pod-uid"}},
				}},
			}}},
		}
		Expect(api.Create(ctx, commit)).To(Succeed())
		commit.Status.StartTime = ptrToTime(metav1.Now())
		commit.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded", Message: "commit deadline exceeded"},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded", Message: "commit deadline exceeded"},
		}
		Expect(api.Status().Update(ctx, commit)).To(Succeed())

		req := ctrl.Request{NamespacedName: key}
		result, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(api.Get(ctx, key, snapshot)).To(Succeed())
		Expect(snapshot.Status.Phase).To(Equal(sandboxv1alpha1.SandboxSnapshotPhaseCommitting))
		Expect(snapshot.Status.SourceRecoveryPodUID).To(Equal("original-pod-uid"))
		Expect(findSnapshotRecovery(snapshot)).NotTo(BeNil())
		Expect(findSnapshotRecovery(snapshot).Reason).To(Equal(sourceRecoverySubmitted))

		recovery := &batchv1.Job{}
		recoveryKey := client.ObjectKey{Namespace: snapshot.Namespace, Name: r.getUnpauseJobName(snapshot)}
		Expect(api.Get(ctx, recoveryKey, recovery)).To(Succeed())
		Expect(metav1.IsControlledBy(recovery, snapshot)).To(BeTrue())
		Expect(imageCommitterEnvValue(recovery, "SOURCE_POD_UID")).To(Equal("original-pod-uid"))
		Expect(recovery.Spec.TTLSecondsAfterFinished).NotTo(BeNil())
		Expect(api.Delete(ctx, commit)).To(Succeed())

		// The API server has persisted the failure decision, but the Job
		// controller has not added the terminal Failed condition.
		recovery.Status.StartTime = ptrToTime(metav1.Now())
		recovery.Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue,
			Reason: "DeadlineExceeded", Message: "recovery deadline exceeded",
		}}
		Expect(api.Status().Update(ctx, recovery)).To(Succeed())
		result, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(api.Get(ctx, key, snapshot)).To(Succeed())
		Expect(snapshot.Status.Phase).To(Equal(sandboxv1alpha1.SandboxSnapshotPhaseFailed))
		failed := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		Expect(failed).NotTo(BeNil())
		Expect(failed.Message).To(Equal("commit deadline exceeded; source recovery failed: recovery deadline exceeded"))
	})
})

type resetUnpauseJobClient struct {
	client.Client
	jobName string
	reset   error
	persist bool
	calls   int
}

func (c *resetUnpauseJobClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	job, ok := obj.(*batchv1.Job)
	if !ok || job.Name != c.jobName {
		return c.Client.Create(ctx, obj, opts...)
	}
	c.calls++
	if c.calls > 1 {
		return c.Client.Create(ctx, obj, opts...)
	}
	if c.persist {
		if err := c.Client.Create(ctx, obj, opts...); err != nil {
			return err
		}
	}
	return c.reset
}

var _ = DescribeTable("Snapshot source recovery after a connection reset",
	func(persist, expired bool) {
		api, err := client.New(cfg, client.Options{Scheme: k8sManager.GetScheme()})
		Expect(err).NotTo(HaveOccurred())
		r := &SandboxSnapshotReconciler{
			Client: api, APIReader: k8sManager.GetAPIReader(),
			Scheme: api.Scheme(), Recorder: record.NewFakeRecorder(10),
		}
		snapshot := &sandboxv1alpha1.SandboxSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "source-recovery-reset-", Namespace: "default",
				Finalizers: []string{sandboxSnapshotFinalizer},
			},
			Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "source"},
		}
		Expect(api.Create(ctx, snapshot)).To(Succeed())
		key := client.ObjectKeyFromObject(snapshot)
		snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:              sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			ObservedGeneration: snapshot.Generation,
			SourcePodName:      "source-pod", SourceNodeName: "source-node",
			SourceRecoveryPodUID: "original-pod-uid",
			Containers:           []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "app"}},
		}
		markSnapshotRecovery(&snapshot.Status, "commit failed")
		if expired {
			findSnapshotRecovery(snapshot).LastTransitionTime = ptrToTime(metav1.NewTime(time.Now().Add(-r.getCommitJobTimeout() - time.Minute)))
		}
		Expect(api.Status().Update(ctx, snapshot)).To(Succeed())

		reset := fmt.Errorf("create recovery Job: %w", &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET})
		recoveryKey := client.ObjectKey{Namespace: snapshot.Namespace, Name: r.getUnpauseJobName(snapshot)}
		injected := &resetUnpauseJobClient{Client: api, jobName: recoveryKey.Name, reset: reset, persist: persist}
		r.Client = injected
		req := ctrl.Request{NamespacedName: key}
		result, err := r.Reconcile(ctx, req)
		Expect(injected.calls).To(Equal(1))
		Expect(api.Get(ctx, key, snapshot)).To(Succeed())

		if expired {
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(snapshot.Status.Phase).To(Equal(sandboxv1alpha1.SandboxSnapshotPhaseFailed))
			Expect(apierrors.IsNotFound(api.Get(ctx, recoveryKey, &batchv1.Job{}))).To(BeTrue())
			return
		}

		Expect(snapshot.Status.Phase).To(Equal(sandboxv1alpha1.SandboxSnapshotPhaseCommitting))
		if !persist {
			Expect(err).To(MatchError(reset))
			Expect(findSnapshotRecovery(snapshot)).NotTo(BeNil())
			Expect(findSnapshotRecovery(snapshot).Reason).To(Equal(sourceRecoveryPending))
			Expect(apierrors.IsNotFound(api.Get(ctx, recoveryKey, &batchv1.Job{}))).To(BeTrue())
			result, err = r.Reconcile(ctx, req)
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(api.Get(ctx, key, snapshot)).To(Succeed())
		Expect(findSnapshotRecovery(snapshot)).NotTo(BeNil())
		Expect(findSnapshotRecovery(snapshot).Reason).To(Equal(sourceRecoverySubmitted))
		recovery := &batchv1.Job{}
		Expect(api.Get(ctx, recoveryKey, recovery)).To(Succeed())
		Expect(metav1.IsControlledBy(recovery, snapshot)).To(BeTrue())
		Expect(recovery.Spec.TTLSecondsAfterFinished).NotTo(BeNil())
		expectedCalls := 1
		if !persist {
			expectedCalls = 2
		}
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(injected.calls).To(Equal(expectedCalls))
	},
	Entry("retries creation when the Job was not persisted", false, false),
	Entry("reuses the Job when it was persisted before the reset", true, false),
	Entry("stops retrying once the recovery deadline has passed", false, true),
)
