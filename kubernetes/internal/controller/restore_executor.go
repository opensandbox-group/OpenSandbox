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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/noderuntime"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)

const (
	defaultRestoreTimeout = 15 * time.Minute
	defaultExecdPort      = 44772
	annotationRestorePod  = "sandbox.opensandbox.io/restore-pod"
	// annotationRestorePodName records the name of an adopted warm-prebuilt
	// Pod. Restore Pods normally use restorePodName(bs.Name), but a prebuilt
	// Pod was created before the BatchSandbox existed.
	AnnotationRestorePodName = "sandbox.opensandbox.io/restore-pod-name"
	restoreSchedulingGate    = "sandbox.opensandbox.io/restore-consumer"

	// LabelPrebuiltRestorePod marks a gated restore Pod created during warm.
	LabelPrebuiltRestorePod = "sandbox.opensandbox.io/prebuilt-restore-pod"
	// LabelPrebuiltRestoreSnapshotUID scopes prebuilt Pods to one snapshot.
	LabelPrebuiltRestoreSnapshotUID = "sandbox.opensandbox.io/prebuilt-restore-snapshot-uid"
	// AnnotationPrebuiltRestorePod marks a Pod created by warm preparation
	// before any restore request existed.
	AnnotationPrebuiltRestorePod = "sandbox.opensandbox.io/prebuilt-restore-pod"
)

// RestoreHealthProbe is the post-Ready gate for a restored VM. A Kubernetes
// Pod Ready condition only proves that kubelet considers the container ready;
// the restore contract also requires the in-sandbox execd endpoint to answer.
type RestoreHealthProbe func(context.Context, *corev1.Pod) error

// KubernetesRestoreExecutor creates the standard restore Pod and advances it
// only after kubelet Ready plus the execd health gate. It never talks directly
// to containerd or Kata; CRI performs phase-one/phase-two restore from the Pod
// annotations and RuntimeClass selected by BuildRestorePodTemplate.
type RuntimeInfoVerifier func(context.Context, string, *sandboxv1alpha1.RuntimeFingerprint, time.Time) error

type KubernetesRestoreExecutor struct {
	RuntimeInfoVerifier     RuntimeInfoVerifier
	RuntimeInfoNamespace    string
	Client                  client.Client
	APIReader               client.Reader
	Scheme                  *runtime.Scheme
	HealthProbe             RestoreHealthProbe
	Timeout                 time.Duration
	Now                     func() time.Time
	ContinuationTestEnabled bool
}

func (e *KubernetesRestoreExecutor) Execute(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (sandboxv1alpha1.BatchSandboxPhase, string, error) {
	if e == nil || e.Client == nil {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonCapabilityNotSupported, nil
	}
	if bs == nil || strings.TrimSpace(bs.Spec.RestoreFromSnapshot) == "" {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotFound, nil
	}
	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = defaultRestoreTimeout
	}
	if err := e.ensureRestoreMetadata(ctx, bs, now, timeout); err != nil {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}
	// A Pending object carrying the old timeout condition is the explicit
	// server retry bridge. The reconciler rotates its attempt/deadline before
	// invoking the executor; do not let the stale deadline win this transition.
	if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePending && restoreTimeoutCondition(bs) {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
	}
	if restoreTimedOut(bs) || ((!restoreTimeoutCondition(bs) || bs.Status.Phase != sandboxv1alpha1.BatchSandboxPhasePending) && restoreDeadlineExceeded(bs, now, timeout)) {
		if err := e.cleanupTimedOutRestore(ctx, bs); err != nil {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", err
		}
		if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed {
			return sandboxv1alpha1.BatchSandboxPhaseSucceed, "", nil
		}
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreTimeout, nil
	}
	// Deletion retains the consumer through this persisted attempt deadline.
	// All subsequent reads, health calls, and Pod creation share its bound.
	deadline, err := time.Parse(time.RFC3339Nano, bs.Annotations[AnnotationRestoreDeadline])
	if err != nil {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}
	operationCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ctx = operationCtx
	if err := ctx.Err(); err != nil {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}

	snapshotCheckStarted := time.Now()
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := e.readClient().Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Spec.RestoreFromSnapshot}, snapshot); err != nil {
		if apierrors.IsNotFound(err) {
			return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotFound, nil
		}
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}
	// The reconciler's earlier read is not a fence for this second read.
	// Recheck the accepted identity and phase before creating or adopting a Pod.
	if phase, reason := restoreSnapshotGate(bs, snapshot); phase != "" {
		return phase, reason, nil
	}
	continuation := e.continuationTestEnabled(bs)
	template, err := buildRestorePodTemplate(bs, snapshot, continuation)
	if err != nil {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible, nil
	}
	if err := e.verifyNodeRuntime(ctx, snapshot); err != nil {
		return runtimeGateResult(err)
	}
	snapshotCheckFinished := time.Now()
	podName := restorePodNameFor(bs)
	pod := &corev1.Pod{}
	getErr := e.readClient().Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: podName}, pod)
	if apierrors.IsNotFound(getErr) {
		current := &sandboxv1alpha1.BatchSandbox{}
		if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(bs), current); err != nil {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", err
		}
		if !sameRestoreRequest(current, bs) || !slices.Contains(current.Finalizers, snapshotuse.RestoreConsumerFinalizer) || current.Annotations[AnnotationRestoreDeadline] != bs.Annotations[AnnotationRestoreDeadline] || current.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed || current.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseFailed {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", fmt.Errorf("restore consumer changed before Pod creation")
		}
		if err := ctx.Err(); err != nil {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", err
		}
		// Warm may have prebuilt this exact Pod. Adopt it instead of creating a
		// second one; a fresh Pod is only created when nothing compatible exists.
		adopted, err := e.findOrAdoptRestorePod(ctx, bs, snapshot, template, continuation)
		if err != nil {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", err
		}
		if adopted != nil {
			pod, podName, getErr = adopted, adopted.Name, nil
		} else {
			pod = &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: bs.Namespace,
					Labels: map[string]string{
						labelBatchSandboxNameKey:     bs.Name,
						labelBatchSandboxPodIndexKey: "0",
					},
					Annotations: map[string]string{
						AnnotationRestoreSnapshotUID:        string(snapshot.UID),
						AnnotationRestoreSnapshotGeneration: strconv.FormatInt(snapshot.Generation, 10),
						AnnotationRestoreAttempt:            strconv.Itoa(restoreAttempt(bs)),
						annotationRestorePod:                "true",
						AnnotationRestoreContinuationTest:   strconv.FormatBool(continuation),
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(bs, sandboxv1alpha1.GroupVersion.WithKind("BatchSandbox"))},
				},
				Spec: template.Spec,
			}
			for key, value := range template.Labels {
				pod.Labels[key] = value
			}
			for key, value := range template.Annotations {
				pod.Annotations[key] = value
			}
			// Template metadata is caller-controlled. Stamp identity last so it
			// cannot redirect the controller's ownership or snapshot binding.
			pod.Labels[labelBatchSandboxNameKey] = bs.Name
			pod.Labels[labelBatchSandboxPodIndexKey] = "0"
			pod.Annotations[AnnotationRestoreSnapshotUID] = string(snapshot.UID)
			pod.Annotations[AnnotationRestoreSnapshotGeneration] = strconv.FormatInt(snapshot.Generation, 10)
			pod.Annotations[AnnotationRestoreAttempt] = strconv.Itoa(restoreAttempt(bs))
			pod.Annotations[annotationRestorePod] = "true"
			pod.Annotations[AnnotationRestoreContinuationTest] = strconv.FormatBool(continuation)
			// A delayed API Create may commit after the consumer has been deleted.
			// Never make that first write runnable. nodeName bypasses the scheduler;
			// the validated source-node selector supplies placement instead.
			pod.Spec.NodeName = ""
			if !hasRestoreSchedulingGate(pod) {
				pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: restoreSchedulingGate})
			}
			createStarted := time.Now()
			if err := e.Client.Create(ctx, pod); err != nil {
				if !apierrors.IsAlreadyExists(err) {
					return sandboxv1alpha1.BatchSandboxPhasePending, "", err
				}
			} else {
				logRestoreStage(ctx, bs, pod, "pod_created", createStarted,
					"snapshotCheckStartedAtUTC", snapshotCheckStarted.UTC().Format(time.RFC3339Nano),
					"snapshotCheckFinishedAtUTC", snapshotCheckFinished.UTC().Format(time.RFC3339Nano),
					"snapshotCheckDurationMs", snapshotCheckFinished.Sub(snapshotCheckStarted).Milliseconds())
			}
			return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
		}
	}
	if getErr != nil {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", getErr
	}
	if !restorePodMatchesRequest(pod, bs, snapshot, template, continuation) {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed, nil
	}
	if hasRestoreSchedulingGate(pod) {
		if err := e.activateRestorePod(ctx, bs, snapshot, pod, continuation); err != nil {
			return runtimeGateResult(err)
		}
	}
	if len(pod.Spec.SchedulingGates) > 0 {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed, nil
	}
	wasReady := utils.IsPodReady(pod)
	var earlyContainerID string
	if !wasReady {
		earlyContainerID = runningRestoreContainerID(pod)
		if pod.Status.Phase != corev1.PodRunning || pod.Spec.NodeName == "" || pod.Spec.HostNetwork || net.ParseIP(pod.Status.PodIP) == nil || earlyContainerID == "" {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
		}
	}
	var readyFields []any
	logger := logf.FromContext(ctx).V(1)
	if wasReady {
		readyFields = restoreReadyLogFields(pod, time.Now())
		if logger.Enabled() {
			logger.Info("VM restore probing Ready Pod", append(restoreLogKeys(bs, pod), readyFields...)...)
		}
	}
	probe := e.HealthProbe
	if probe == nil {
		probe = ProbeExecdHTTP
	}
	probeCtx := ctx
	cancelProbe := func() {}
	if !wasReady {
		// A speculative probe must not tie up the Ready watch behind the full HTTP timeout.
		probeCtx, cancelProbe = context.WithTimeout(ctx, 200*time.Millisecond)
	}
	probeStarted := time.Now()
	probeErr := probe(probeCtx, pod)
	probeFinished := time.Now()
	cancelProbe()
	if probeErr != nil {
		if restoreDeadlineExceeded(bs, now, timeout) {
			return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreTimeout, nil
		}
		return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
	}
	if logger.Enabled() {
		msg := "VM restore Ready Pod passed execd probe"
		if !wasReady {
			msg = "VM restore pre-Ready Pod passed execd probe"
		}
		logger.Info(msg, append(restoreLogKeys(bs, pod),
			"probeFinishedAtUTC", probeFinished.UTC().Format(time.RFC3339Nano),
			"durationMs", probeFinished.Sub(probeStarted).Milliseconds())...)
	}
	// Health checks can span deletion or replacement. The responding process
	// must still belong to the same accepted Pod and snapshot when we finish.
	currentSnapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(snapshot), currentSnapshot); err != nil {
		if apierrors.IsNotFound(err) {
			return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotFound, nil
		}
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}
	if phase, reason := restoreSnapshotGate(bs, currentSnapshot); phase != "" {
		return phase, reason, nil
	}
	currentTemplate, err := buildRestorePodTemplate(bs, currentSnapshot, continuation)
	if err != nil {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible, nil
	}
	currentPod := &corev1.Pod{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(pod), currentPod); err != nil {
		if apierrors.IsNotFound(err) {
			return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed, nil
		}
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}
	if currentPod.UID != pod.UID || !restorePodMatchesRequest(currentPod, bs, currentSnapshot, currentTemplate, continuation) || currentPod.Status.Phase == corev1.PodFailed || currentPod.Status.Phase == corev1.PodSucceeded {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed, nil
	}
	if !utils.IsPodReady(currentPod) {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
	}
	if !wasReady {
		// Pod UID and IP may survive a restart. Never use a speculative
		// response from a different container instance to publish the endpoint.
		if runningRestoreContainerID(currentPod) != earlyContainerID {
			return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
		}
		readyFields = restoreReadyLogFields(currentPod, time.Now())
	}
	if net.ParseIP(currentPod.Status.PodIP) == nil || currentPod.Status.PodIP != pod.Status.PodIP {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
	}
	if err := e.verifyNodeRuntime(ctx, currentSnapshot); err != nil {
		return runtimeGateResult(err)
	}
	endpointStarted := time.Now()
	published, err := e.publishRestoreEndpoint(ctx, bs, currentPod.Status.PodIP)
	if err != nil {
		return sandboxv1alpha1.BatchSandboxPhasePending, "", err
	}
	endpointFinished := time.Now()
	if published {
		// Emit the successful probe only for the reconcile that advances endpoint publication.
		logRestoreStageAt(ctx, bs, pod, "execd_healthy", probeStarted, probeFinished, readyFields...)
		logRestoreStageAt(ctx, bs, currentPod, "endpoint_published", endpointStarted, endpointFinished)
	}
	return sandboxv1alpha1.BatchSandboxPhaseSucceed, "", nil
}

func runningRestoreContainerID(pod *corev1.Pod) string {
	if len(pod.Spec.Containers) != 1 {
		return ""
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == pod.Spec.Containers[0].Name && status.State.Running != nil {
			return status.ContainerID
		}
	}
	return ""
}

func restoreReadyLogFields(pod *corev1.Pod, observedAt time.Time) []any {
	fields := []any{"readyObservedAtUTC", observedAt.UTC().Format(time.RFC3339Nano)}
	if ready := restorePodReadyCondition(pod.Status); ready != nil && !ready.LastTransitionTime.IsZero() {
		fields = append(fields, "podReadyTransitionUTC", ready.LastTransitionTime.UTC().Format(time.RFC3339Nano))
	}
	return fields
}

func logRestoreStage(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod, stage string, started time.Time, fields ...any) {
	logRestoreStageAt(ctx, bs, pod, stage, started, time.Now(), fields...)
}

func logRestoreStageAt(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod, stage string, started, finished time.Time, fields ...any) {
	keys := append(restoreLogKeys(bs, pod), "stage", stage,
		"startedAtUTC", started.UTC().Format(time.RFC3339Nano), "finishedAtUTC", finished.UTC().Format(time.RFC3339Nano),
		"durationMs", finished.Sub(started).Milliseconds())
	logf.FromContext(ctx).Info("VM restore stage completed", append(keys, fields...)...)
}

func restoreLogKeys(bs *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod) []any {
	keys := []any{
		"namespace", bs.Namespace, "batchSandbox", bs.Name, "batchSandboxUID", string(bs.UID),
		"snapshotUID", bs.Annotations[AnnotationRestoreSnapshotUID], "attempt", restoreAttempt(bs),
	}
	if pod != nil {
		keys = append(keys, "pod", pod.Name, "podUID", string(pod.UID))
	}
	return keys
}

func (e *KubernetesRestoreExecutor) continuationTestEnabled(bs *sandboxv1alpha1.BatchSandbox) bool {
	return e != nil && e.ContinuationTestEnabled && bs != nil && strings.EqualFold(strings.TrimSpace(bs.Annotations[AnnotationRestoreContinuationTest]), "true")
}

func buildRestorePodTemplate(bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot, continuation bool) (*corev1.PodTemplateSpec, error) {
	if continuation {
		return BuildRestoreContinuationPodTemplate(bs, snapshot)
	}
	return BuildRestorePodTemplate(bs, snapshot)
}

func (e *KubernetesRestoreExecutor) ensureRestoreMetadata(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, now time.Time, timeout time.Duration) error {
	if bs == nil {
		return nil
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(bs), current); err != nil {
		return err
	}
	if !sameRestoreRequest(current, bs) {
		return fmt.Errorf("restore request changed before metadata initialization")
	}
	base := current.DeepCopy()
	_, attemptOK := parseRestoreAttempt(current.Annotations[AnnotationRestoreAttempt])
	deadline, deadlineErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(current.Annotations[AnnotationRestoreDeadline]))
	changed := false
	bound, err := snapshotuse.SealRestoreConsumerBinding(current)
	if err != nil {
		return err
	}
	changed = bound
	if !attemptOK || deadlineErr != nil || deadline.IsZero() {
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		deadline = now.Add(timeout)
		if !current.CreationTimestamp.IsZero() {
			deadline = current.CreationTimestamp.Time.Add(timeout)
		}
		current.Annotations[AnnotationRestoreAttempt] = strconv.Itoa(restoreAttempt(current))
		current.Annotations[AnnotationRestoreDeadline] = deadline.UTC().Format(time.RFC3339Nano)
		changed = true
	}
	if !slices.Contains(current.Finalizers, snapshotuse.RestoreConsumerFinalizer) {
		current.Finalizers = append(current.Finalizers, snapshotuse.RestoreConsumerFinalizer)
		changed = true
	}
	if changed {
		if err := e.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	bs.Annotations = current.Annotations
	bs.Finalizers = current.Finalizers
	return nil
}

func restoreDeadlineExceeded(bs *sandboxv1alpha1.BatchSandbox, now time.Time, timeout time.Duration) bool {
	if bs == nil {
		return false
	}
	if deadline, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(bs.Annotations[AnnotationRestoreDeadline])); err == nil && !deadline.IsZero() {
		return !now.Before(deadline)
	}
	return !bs.CreationTimestamp.IsZero() && now.Sub(bs.CreationTimestamp.Time) >= timeout
}

// Claim the terminal result with a status resourceVersion CAS before deleting
// anything. Success publication uses the same terminal-state fence, so only
// one outcome can win even when separate managers reconcile the same request.
func (e *KubernetesRestoreExecutor) cleanupTimedOutRestore(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) error {
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(bs), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !sameRestoreRequest(current, bs) {
		return nil
	}
	claimedAttempt := restoreAttempt(current)
	if current.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed || (current.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseFailed && !restoreTimedOut(current)) {
		bs.Status = *current.Status.DeepCopy()
		return nil
	}
	if !restoreTimedOut(current) {
		current.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
		applyBatchSandboxPhaseConditions(&current.Status)
		setConditionInStatus(&current.Status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, ReasonRestoreTimeout, "restore execution failed")
		if err := e.Client.Status().Update(ctx, current); err != nil {
			return err
		}
	}
	bs.Status = *current.Status.DeepCopy()
	// Re-read the authoritative object after the status CAS. An explicit retry
	// may have rotated the attempt while the status update was in flight; in
	// that case this stale timeout worker must not delete the new Pod or return
	// a failure that can overwrite the retry result.
	latest := &sandboxv1alpha1.BatchSandbox{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(current), latest); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !sameRestoreRequest(latest, bs) || restoreAttempt(latest) != claimedAttempt || latest.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseFailed || !restoreTimedOut(latest) {
		bs.Status = *latest.Status.DeepCopy()
		bs.Annotations = latest.Annotations
		return nil
	}
	current = latest
	bs.Status = *current.Status.DeepCopy()
	// An executor may have published an address just before the timeout won
	// the terminal status CAS. Remove it before stopping the failed instance.
	if _, exists := current.Annotations[annotationSandboxEndpoints]; exists {
		patch := client.MergeFromWithOptions(current.DeepCopy(), client.MergeFromWithOptimisticLock{})
		delete(current.Annotations, annotationSandboxEndpoints)
		if err := e.Client.Patch(ctx, current, patch); err != nil {
			return err
		}
	}
	pod := &corev1.Pod{}
	key := types.NamespacedName{Namespace: bs.Namespace, Name: restorePodNameFor(current)}
	if err := e.readClient().Get(ctx, key, pod); err != nil {
		return client.IgnoreNotFound(err)
	}
	owner := metav1.GetControllerOf(pod)
	if bs.UID == "" || pod.UID == "" || owner == nil || owner.UID != bs.UID || owner.Name != bs.Name || owner.Kind != "BatchSandbox" || owner.APIVersion != sandboxv1alpha1.GroupVersion.String() || pod.Annotations[annotationRestorePod] != "true" {
		return nil
	}
	for _, annotation := range []string{AnnotationRestoreSnapshotUID, AnnotationRestoreSnapshotGeneration} {
		if bs.Annotations[annotation] == "" || pod.Annotations[annotation] != bs.Annotations[annotation] {
			return nil
		}
	}
	if podAttempt, ok := parseRestoreAttempt(pod.Annotations[AnnotationRestoreAttempt]); ok && podAttempt != claimedAttempt {
		return nil
	}
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	return client.IgnoreNotFound(e.Client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}))
}

func restoreTimedOut(bs *sandboxv1alpha1.BatchSandbox) bool {
	if bs.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseFailed {
		return false
	}
	for _, condition := range bs.Status.Conditions {
		if condition.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && condition.Status == sandboxv1alpha1.ConditionTrue && condition.Reason == ReasonRestoreTimeout {
			return true
		}
	}
	return false
}

// The normal reconciliation path is bypassed by restore. Publish the existing
// endpoint annotation contract before success, fenced to the accepted request.
func (e *KubernetesRestoreExecutor) publishRestoreEndpoint(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, podIP string) (bool, error) {
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(bs), current); err != nil {
		return false, err
	}
	if !sameRestoreRequest(current, bs) {
		return false, fmt.Errorf("restore request changed before endpoint publication")
	}
	switch current.Status.Phase {
	case sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed:
		return false, fmt.Errorf("restore already reached a terminal phase before endpoint publication")
	}
	raw, err := json.Marshal([]string{podIP})
	if err != nil {
		return false, err
	}
	if current.Annotations[annotationSandboxEndpoints] == string(raw) {
		return false, nil
	}
	patch := client.MergeFromWithOptions(current.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[annotationSandboxEndpoints] = string(raw)
	if err := e.Client.Patch(ctx, current, patch); err != nil {
		return false, err
	}
	return true, nil
}

func (e *KubernetesRestoreExecutor) readClient() client.Reader {
	if e.APIReader != nil {
		return e.APIReader
	}
	return e.Client
}

func hasRestoreSchedulingGate(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.SchedulingGates, func(gate corev1.PodSchedulingGate) bool { return gate.Name == restoreSchedulingGate })
}

// Activation and deletion serialize on the existing Pod resourceVersion.
// Deletion cannot release the consumer while this Pod exists; if deletion wins
// first, an activation PATCH cannot recreate or ungate the deleted object.
func (e *KubernetesRestoreExecutor) activateRestorePod(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot, pod *corev1.Pod, continuation bool) error {
	if pod.Spec.NodeName != "" {
		return fmt.Errorf("gated restore Pod has a preassigned node")
	}
	currentSnapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(snapshot), currentSnapshot); err != nil {
		return err
	}
	if phase, reason := restoreSnapshotGate(bs, currentSnapshot); phase != "" {
		return fmt.Errorf("snapshot is not eligible for restore activation: %s", reason)
	}
	template, err := buildRestorePodTemplate(bs, currentSnapshot, continuation)
	if err != nil {
		return err
	}
	if !restorePodMatchesRequest(pod, bs, currentSnapshot, template, continuation) {
		return fmt.Errorf("restore Pod identity changed before activation")
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(bs), current); err != nil {
		return err
	}
	if !sameRestoreRequest(current, bs) || !slices.Contains(current.Finalizers, snapshotuse.RestoreConsumerFinalizer) || current.Annotations[AnnotationRestoreDeadline] != bs.Annotations[AnnotationRestoreDeadline] || current.Annotations[snapshotuse.RestoreConsumerBindingAnnotation] != bs.Annotations[snapshotuse.RestoreConsumerBindingAnnotation] || current.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed || current.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseFailed {
		return fmt.Errorf("restore consumer changed before Pod activation")
	}
	deadline, err := time.Parse(time.RFC3339Nano, current.Annotations[AnnotationRestoreDeadline])
	if err != nil || !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.verifyNodeRuntime(ctx, currentSnapshot); err != nil {
		return err
	}
	base := pod.DeepCopy()
	pod.Spec.SchedulingGates = slices.DeleteFunc(pod.Spec.SchedulingGates, func(gate corev1.PodSchedulingGate) bool { return gate.Name == restoreSchedulingGate })
	started := time.Now()
	if err := e.Client.Patch(ctx, pod, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	logRestoreStage(ctx, bs, pod, "pod_activated", started)
	return nil
}

// An empty phase means this snapshot is eligible for Pod restore validation.
func restoreSnapshotGate(bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot) (sandboxv1alpha1.BatchSandboxPhase, string) {
	if !snapshot.DeletionTimestamp.IsZero() {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotFound
	}
	if restoreSnapshotIdentityMismatch(bs, snapshot) != "" {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotIdentityMismatch
	}
	if snapshot.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseFailed {
		reason := snapshot.Status.ErrorCode
		if reason == "" {
			reason = ReasonSnapshotNotReady
		}
		return sandboxv1alpha1.BatchSandboxPhaseFailed, reason
	}
	if snapshot.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed {
		return sandboxv1alpha1.BatchSandboxPhasePending, ReasonSnapshotNotReady
	}
	if restoreFingerprintMismatch(bs, snapshot) != "" {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible
	}
	return "", ""
}

// A deterministic name alone is not evidence of a restore. Never adopt an
// unrelated or stale Pod, even if it is Ready and serves a healthy execd.
func restorePodMatchesRequest(pod *corev1.Pod, bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot, template *corev1.PodTemplateSpec, continuation bool) bool {
	owner := metav1.GetControllerOf(pod)
	if bs.UID == "" || snapshot.UID == "" || owner == nil || owner.UID != bs.UID || owner.Name != bs.Name || owner.Kind != "BatchSandbox" || owner.APIVersion != sandboxv1alpha1.GroupVersion.String() || !pod.DeletionTimestamp.IsZero() {
		return false
	}
	if pod.Annotations[AnnotationRestoreSnapshotUID] != string(snapshot.UID) || pod.Annotations[AnnotationRestoreSnapshotGeneration] != strconv.FormatInt(snapshot.Generation, 10) || pod.Annotations[annotationRestorePod] != "true" || strings.EqualFold(pod.Annotations[AnnotationRestoreContinuationTest], "true") != continuation {
		return false
	}
	if continuation {
		if _, present := pod.Annotations[AnnotationKataRestoreManifest]; present {
			return false
		}
	} else if pod.Annotations[AnnotationKataRestoreManifest] != snapshot.Status.RestoreManifestDigest {
		return false
	}
	if expectedAttempt, ok := parseRestoreAttempt(bs.Annotations[AnnotationRestoreAttempt]); ok {
		podAttempt, podOK := parseRestoreAttempt(pod.Annotations[AnnotationRestoreAttempt])
		if !podOK || podAttempt != expectedAttempt {
			return false
		}
	}
	if len(pod.Spec.Containers) != 1 || pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != *template.Spec.RuntimeClassName {
		return false
	}
	if continuation {
		if pod.Spec.Containers[0].Image != template.Spec.Containers[0].Image {
			return false
		}
	} else if pod.Spec.Containers[0].Image != snapshot.Status.RestoreImageRef || pod.Spec.Containers[0].ImagePullPolicy != corev1.PullNever {
		return false
	}
	if node := snapshot.Status.SourceNodeName; node != "" && (pod.Spec.NodeSelector["kubernetes.io/hostname"] != node || (pod.Spec.NodeName != "" && pod.Spec.NodeName != node)) {
		return false
	}
	return true
}

// findOrAdoptRestorePod looks for a Pod this restore already owns and then for
// a gated Pod prebuilt during warm. Adoption transfers controller ownership to
// the BatchSandbox before the Pod is ungated.
func (e *KubernetesRestoreExecutor) findOrAdoptRestorePod(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot, template *corev1.PodTemplateSpec, continuation bool) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := e.readClient().List(ctx, pods, client.InNamespace(bs.Namespace), client.MatchingLabels{labelBatchSandboxNameKey: bs.Name}); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.UID != bs.UID || pod.UID == "" || pod.Annotations[annotationRestorePod] != "true" || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if err := e.rememberRestorePodName(ctx, bs, pod.Name); err != nil {
			return nil, err
		}
		return pod, nil
	}
	if continuation || snapshot.UID == "" || strings.TrimSpace(string(snapshot.UID)) == "" {
		return nil, nil
	}
	candidates := &corev1.PodList{}
	if err := e.readClient().List(ctx, candidates, client.InNamespace(bs.Namespace), client.MatchingLabels{
		LabelPrebuiltRestorePod:         "true",
		LabelPrebuiltRestoreSnapshotUID: string(snapshot.UID),
	}); err != nil {
		return nil, err
	}
	for i := range candidates.Items {
		pod := &candidates.Items[i]
		if pod.Name != prebuiltRestorePodName(string(snapshot.UID)) || !prebuiltRestorePodOwnedBySnapshot(pod, snapshot) || !pod.DeletionTimestamp.IsZero() || pod.Spec.NodeName != "" || !hasRestoreSchedulingGate(pod) {
			continue
		}
		if pod.Annotations[AnnotationPrebuiltRestorePod] != "true" ||
			pod.Annotations[AnnotationRestoreSnapshotGeneration] != strconv.FormatInt(snapshot.Generation, 10) ||
			pod.Annotations[AnnotationKataRestoreManifest] != snapshot.Status.RestoreManifestDigest {
			continue
		}
		if !prebuiltRestorePodSpecMatches(pod, template) {
			continue
		}
		if err := e.adoptPrebuiltRestorePod(ctx, bs, snapshot, pod, continuation); err != nil {
			return nil, err
		}
		if err := e.rememberRestorePodName(ctx, bs, pod.Name); err != nil {
			return nil, err
		}
		return pod, nil
	}
	return nil, nil
}

func (e *KubernetesRestoreExecutor) adoptPrebuiltRestorePod(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot, pod *corev1.Pod, continuation bool) error {
	base := pod.DeepCopy()
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(bs, sandboxv1alpha1.GroupVersion.WithKind("BatchSandbox"))}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[labelBatchSandboxNameKey] = bs.Name
	pod.Labels[labelBatchSandboxPodIndexKey] = "0"
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationRestoreSnapshotUID] = string(snapshot.UID)
	pod.Annotations[AnnotationRestoreSnapshotGeneration] = strconv.FormatInt(snapshot.Generation, 10)
	pod.Annotations[AnnotationRestoreAttempt] = strconv.Itoa(restoreAttempt(bs))
	pod.Annotations[annotationRestorePod] = "true"
	pod.Annotations[AnnotationRestoreContinuationTest] = strconv.FormatBool(continuation)
	return e.Client.Patch(ctx, pod, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// rememberRestorePodName records an adopted Pod name so the rest of the
// controller no longer looks for restorePodName(bs.Name).
func (e *KubernetesRestoreExecutor) rememberRestorePodName(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, name string) error {
	if name == restorePodName(bs.Name) {
		return nil
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := e.readClient().Get(ctx, client.ObjectKeyFromObject(bs), current); err != nil {
		return err
	}
	if current.UID != bs.UID || current.Generation != bs.Generation {
		return fmt.Errorf("restore request changed before Pod adoption")
	}
	if current.Annotations[AnnotationRestorePodName] == name {
		if bs.Annotations == nil {
			bs.Annotations = map[string]string{}
		}
		bs.Annotations[AnnotationRestorePodName] = name
		return nil
	}
	base := current.DeepCopy()
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[AnnotationRestorePodName] = name
	if err := e.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if bs.Annotations == nil {
		bs.Annotations = map[string]string{}
	}
	bs.Annotations[AnnotationRestorePodName] = name
	return nil
}

func restorePodName(batchSandboxName string) string {
	name := strings.TrimSuffix(strings.TrimSpace(batchSandboxName), "-")
	if name == "" {
		return "restore-0"
	}
	return name + "-0"
}

// restorePodNameFor returns the name recorded by an adopted prebuilt Pod, or
// the deterministic name used for Pods created by the restore executor.
func restorePodNameFor(bs *sandboxv1alpha1.BatchSandbox) string {
	if bs != nil {
		if name := strings.TrimSpace(bs.Annotations[AnnotationRestorePodName]); name != "" {
			return name
		}
	}
	return restorePodName(bs.GetName())
}

// prebuiltRestorePodSpecMatches verifies that adopting the gated Pod would
// produce the same runtime shape as the current restore request. Mutable
// metadata and admission defaults are excluded; resources, command, mounts and
// scheduling fields are not.
func prebuiltRestorePodSpecMatches(pod *corev1.Pod, template *corev1.PodTemplateSpec) bool {
	if pod == nil || template == nil || len(pod.Spec.Containers) != 1 || len(template.Spec.Containers) != 1 {
		return false
	}
	got, want := &pod.Spec, &template.Spec
	gc, wc := got.Containers[0], want.Containers[0]
	if gc.Name != wc.Name || gc.Image != wc.Image || gc.ImagePullPolicy != wc.ImagePullPolicy {
		return false
	}
	if !slices.Equal(gc.Command, wc.Command) || !slices.Equal(gc.Args, wc.Args) {
		return false
	}
	if !apiequality.Semantic.DeepEqual(gc.Env, wc.Env) || !apiequality.Semantic.DeepEqual(gc.EnvFrom, wc.EnvFrom) ||
		!apiequality.Semantic.DeepEqual(gc.Resources, wc.Resources) || !apiequality.Semantic.DeepEqual(gc.SecurityContext, wc.SecurityContext) ||
		!apiequality.Semantic.DeepEqual(gc.VolumeMounts, wc.VolumeMounts) ||
		!apiequality.Semantic.DeepEqual(gc.VolumeDevices, wc.VolumeDevices) {
		return false
	}
	if !apiequality.Semantic.DeepEqual(got.RuntimeClassName, want.RuntimeClassName) ||
		!apiequality.Semantic.DeepEqual(got.NodeSelector, want.NodeSelector) ||
		!apiequality.Semantic.DeepEqual(got.Tolerations, want.Tolerations) ||
		!apiequality.Semantic.DeepEqual(got.Affinity, want.Affinity) ||
		!apiequality.Semantic.DeepEqual(got.Volumes, want.Volumes) ||
		!apiequality.Semantic.DeepEqual(got.SecurityContext, want.SecurityContext) ||
		!apiequality.Semantic.DeepEqual(got.AutomountServiceAccountToken, want.AutomountServiceAccountToken) ||
		got.PriorityClassName != want.PriorityClassName {
		return false
	}
	if got.HostNetwork != want.HostNetwork || got.HostPID != want.HostPID || got.HostIPC != want.HostIPC ||
		!apiequality.Semantic.DeepEqual(got.ShareProcessNamespace, want.ShareProcessNamespace) {
		return false
	}
	serviceAccount := got.ServiceAccountName
	if serviceAccount == "default" {
		serviceAccount = ""
	}
	return serviceAccount == want.ServiceAccountName
}

// ProbeExecdHTTP is the default in-cluster health gate. OpenSandbox execd
// exposes /ping on port 44772; a non-2xx response keeps the restore Pending.
func ProbeExecdHTTP(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil || strings.TrimSpace(pod.Status.PodIP) == "" {
		return fmt.Errorf("restored Pod has no PodIP")
	}
	address := net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(defaultExecdPort))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/ping", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("execd /ping returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// Compatibility is measured again at each side-effect boundary. API read
// failures remain retryable; only authoritative incompatibility is terminal.
func runtimeGateResult(err error) (sandboxv1alpha1.BatchSandboxPhase, string, error) {
	if errors.Is(err, noderuntime.ErrIncompatible) {
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible, nil
	}
	return sandboxv1alpha1.BatchSandboxPhasePending, "", err
}
func (e *KubernetesRestoreExecutor) verifyNodeRuntime(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) error {
	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	verify := e.RuntimeInfoVerifier
	if verify == nil {
		namespace := e.RuntimeInfoNamespace
		if namespace == "" {
			namespace = noderuntime.DefaultNamespace
		}
		verify = (noderuntime.Reader{APIReader: e.readClient(), Namespace: namespace}).Verify
	}
	return verify(ctx, snapshot.Status.SourceNodeName, snapshot.Status.RuntimeFingerprint, now)
}

func restorePodReadyCondition(status corev1.PodStatus) *corev1.PodCondition {
	for i := range status.Conditions {
		if status.Conditions[i].Type == corev1.PodReady {
			return &status.Conditions[i]
		}
	}
	return nil
}
