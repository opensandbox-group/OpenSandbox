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
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/eviction"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/strategy"
	snapshotcontract "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshot"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
)

const internalPauseSnapshotSuffix = "-pause"
const supportedPauseReplicas int32 = 1

var errNoActivePoolPodsForPause = stderrors.New("no allocated pods found for pooled BatchSandbox")
var errMissingTemplateForResume = stderrors.New("pooled BatchSandbox has no concrete pod template")

const (
	vmStateRestoreVolumeName = "opensandbox-vmstate-restore"
	vmStateRestoreInitName   = "opensandbox-vmstate-restore"
	vmStateRestoreMountPath  = "/run/opensandbox/vmstate"
	// vmStateRestoreHeadroomBytes covers the manifest file and the copied
	// vmstate-loader binary stored next to the VM state payload.
	vmStateRestoreHeadroomBytes int64 = 64 << 20
)

func internalPauseSnapshotName(batchSandboxName string) string {
	// TODO: handle Kubernetes resource name length limits for long BatchSandbox names.
	return batchSandboxName + internalPauseSnapshotSuffix
}

func unsupportedPauseReplicasMessage(replicas *int32) string {
	if replicas == nil {
		return "pause/resume currently supports only BatchSandbox spec.replicas=1; spec.replicas is unset"
	}
	return fmt.Sprintf("pause/resume currently supports only BatchSandbox spec.replicas=1; got spec.replicas=%d", *replicas)
}

func ensureImagePullSecret(template *corev1.PodTemplateSpec, secretName string) {
	if template == nil || secretName == "" {
		return
	}
	for _, secret := range template.Spec.ImagePullSecrets {
		if secret.Name == secretName {
			return
		}
	}
	template.Spec.ImagePullSecrets = append(template.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: secretName})
}

func snapshotFailureMessage(snapshot *sandboxv1alpha1.SandboxSnapshot) string {
	for _, cond := range snapshot.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed && cond.Status == sandboxv1alpha1.ConditionTrue && cond.Message != "" {
			return cond.Message
		}
	}
	return "snapshot failed"
}

func copyPodTemplateMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	copied := make(map[string]string, len(values))
	for key, value := range values {
		copied[key] = value
	}
	if len(copied) == 0 {
		return nil
	}
	return copied
}

func sourcePodTemplateForPause(pod *corev1.Pod) *corev1.PodTemplateSpec {
	if pod == nil {
		return nil
	}
	labels := copyPodTemplateMap(pod.Labels)
	delete(labels, labelPoolName)
	delete(labels, labelPoolRevision)
	delete(labels, labelBatchSandboxNameKey)
	delete(labels, labelBatchSandboxPodIndexKey)
	delete(labels, eviction.LabelEvict)

	spec := *pod.Spec.DeepCopy()
	spec.NodeName = ""
	pinPodNameSubPaths(&spec, pod.Name)

	return &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: copyPodTemplateMap(pod.Annotations),
		},
		Spec: spec,
	}
}

// pinPodNameSubPaths freezes subPathExpr values derived from metadata.name. The
// resumed Pod gets a different name, so an unresolved $(POD_NAME) would mount a
// different directory than the paused Pod used. Volumes created per Pod start
// empty on resume, so their mounts keep following the new Pod name.
func pinPodNameSubPaths(spec *corev1.PodSpec, podName string) {
	podScoped := map[string]bool{}
	for _, volume := range spec.Volumes {
		podScoped[volume.Name] = volume.EmptyDir != nil || volume.Ephemeral != nil || volume.CSI != nil
	}
	for i := range spec.InitContainers {
		pinContainerPodNameSubPaths(&spec.InitContainers[i], podName, podScoped)
	}
	for i := range spec.Containers {
		pinContainerPodNameSubPaths(&spec.Containers[i], podName, podScoped)
	}
}

func pinContainerPodNameSubPaths(container *corev1.Container, podName string, podScoped map[string]bool) {
	// The last definition of a name wins, as in kubelet env resolution.
	podNameVars := map[string]bool{}
	for _, env := range container.Env {
		podNameVars[env.Name] = env.ValueFrom != nil && env.ValueFrom.FieldRef != nil &&
			env.ValueFrom.FieldRef.FieldPath == "metadata.name"
	}
	for i := range container.VolumeMounts {
		mount := &container.VolumeMounts[i]
		if mount.SubPathExpr == "" || podScoped[mount.Name] {
			continue
		}
		if resolved, ok := resolvePodNameSubPathExpr(mount.SubPathExpr, podNameVars, podName); ok {
			// Kubernetes rejects a mount that sets both fields.
			mount.SubPath = resolved
			mount.SubPathExpr = ""
		}
	}
}

// resolvePodNameSubPathExpr resolves expressions made of literal text and
// $(VAR) references to metadata.name env vars. Anything else, including $$
// escapes and other variables, is reported as unsupported and left to kubelet.
func resolvePodNameSubPathExpr(expr string, podNameVars map[string]bool, podName string) (string, bool) {
	var resolved strings.Builder
	for rest := expr; rest != ""; {
		start := strings.IndexByte(rest, '$')
		if start < 0 {
			resolved.WriteString(rest)
			break
		}
		resolved.WriteString(rest[:start])
		rest = rest[start:]
		if !strings.HasPrefix(rest, "$(") {
			return "", false
		}
		end := strings.IndexByte(rest, ')')
		if end < 0 || !podNameVars[rest[2:end]] {
			return "", false
		}
		resolved.WriteString(podName)
		rest = rest[end+1:]
	}
	return resolved.String(), true
}

func (r *BatchSandboxReconciler) deleteInternalPauseSnapshot(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) error {
	log := logf.FromContext(ctx)
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: internalPauseSnapshotName(bs.Name)}, snapshot); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if snapshot.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed {
		return nil
	}
	if err := r.Delete(ctx, snapshot); err != nil && !errors.IsNotFound(err) {
		return err
	}
	log.Info("Deleted SandboxSnapshot after successful resume", "snapshot", snapshot.Name)
	return nil
}

func (r *BatchSandboxReconciler) hasReadyResumePod(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (bool, error) {
	poolStrategy := strategy.NewPoolStrategy(bs)
	if poolStrategy.IsPooledMode() {
		alloc, err := parseSandboxAllocation(bs)
		if err != nil {
			return false, err
		}
		for _, podName := range alloc.Pods {
			pod := &corev1.Pod{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: podName}, pod); err != nil {
				if errors.IsNotFound(err) {
					continue
				}
				return false, err
			}
			if utils.IsPodReady(pod) {
				return true, nil
			}
		}
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList,
		client.InNamespace(bs.Namespace),
		client.MatchingLabels{labelBatchSandboxNameKey: bs.Name},
	); err != nil {
		return false, err
	}
	for i := range podList.Items {
		if utils.IsPodReady(&podList.Items[i]) {
			return true, nil
		}
	}

	pod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, batchSandboxFirstPodIndex)}, pod); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return utils.IsPodReady(pod), nil
}

// dispatchPauseResume implements the 5-case dispatch table from the design doc.
// Returns (result, handled, error). If handled=true, the caller should return immediately.
func (r *BatchSandboxReconciler) dispatchPauseResume(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)
	generation := bs.Generation
	pauseObservedGen := bs.Status.PauseObservedGeneration
	pause := bs.Spec.Pause

	// In-progress phases take priority over generation checks so that controller-owned
	// spec mutations (template solidification, image replacement, pool detachment) do not
	// get mistaken for new external pause/resume requests.
	log.Info("Dispatch: checking phase", "currentPhase", bs.Status.Phase, "generation", generation, "pauseObservedGen", pauseObservedGen, "pause", pause)
	if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseResuming {
		log.Info("Dispatch: phase is Resuming, continuing resume")
		result, err := r.continueResume(ctx, bs)
		if err != nil {
			return result, true, err
		}
		// Return handled=false to let normal flow update phase from Resuming to Succeed.
		return result, false, nil
	}
	if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePausing {
		log.Info("Dispatch: phase is Pausing, syncing pause state")
		result, err := r.syncPauseOrClear(ctx, bs)
		return result, true, err
	}

	if generation > pauseObservedGen {
		if pause != nil {
			// Completed is terminal: pausing would snapshot a dead workload and
			// resuming would re-run a finished one. Refuse the intent, keep the
			// sticky phase, and ACK the generation so the request is not retried.
			if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseCompleted {
				log.Info("Dispatch: refusing pause/resume intent on a Completed sandbox", "generation", generation, "pause", *pause)
				conditionType := sandboxv1alpha1.BatchSandboxConditionResumeFailed
				operation := "resume"
				if *pause {
					conditionType = sandboxv1alpha1.BatchSandboxConditionPauseFailed
					operation = "pause"
				}
				if err := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseCompleted, ""); err != nil {
					return ctrl.Result{}, true, err
				}
				if err := r.setCondition(ctx, bs, conditionType, sandboxv1alpha1.ConditionTrue, "SandboxCompleted", fmt.Sprintf("Cannot %s: sandbox has completed", operation)); err != nil {
					return ctrl.Result{}, true, err
				}
				return ctrl.Result{}, true, nil
			}
			if *pause {
				if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePaused {
					// Already paused: a generation bump (for example a renew-only spec
					// change) is not a new pause request.
					log.Info("Dispatch: already Paused, skipping pause", "generation", generation, "pauseObservedGeneration", pauseObservedGen)
					return ctrl.Result{}, false, nil
				}
				log.Info("Dispatch: handlePause", "generation", generation, "pauseObservedGeneration", pauseObservedGen)
				result, err := r.handlePause(ctx, bs)
				return result, true, err
			}
			if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed ||
				bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePending {
				// spec.pause stays false after a resume, so the resume's own template
				// rewrite or a renew-only spec change also lands here. A live sandbox
				// has nothing to resume; the normal flow ACKs the generation.
				log.Info("Dispatch: sandbox is not paused, skipping resume", "generation", generation, "pauseObservedGeneration", pauseObservedGen, "currentPhase", bs.Status.Phase)
				return ctrl.Result{}, false, nil
			}
			if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseFailed &&
				(bs.Spec.Template == nil ||
					(hasTrueBatchSandboxCondition(bs.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionPauseFailed) &&
						!hasTrueBatchSandboxCondition(bs.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))) {
				reason := "SandboxFailed"
				msg := "Cannot resume: sandbox is in Failed state"
				if bs.Spec.Template == nil {
					reason = "NoTemplate"
					msg = "Cannot resume: sandbox failed without a concrete pod template"
				}
				log.Info("Dispatch: refusing resume on Failed sandbox", "generation", generation, "pauseObservedGeneration", pauseObservedGen, "reason", reason)
				if err := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseFailed, ""); err != nil {
					return ctrl.Result{}, true, err
				}
				if err := r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, reason, msg); err != nil {
					return ctrl.Result{}, true, err
				}
				return ctrl.Result{}, true, nil
			}
			log.Info("Dispatch: handleResume", "generation", generation, "pauseObservedGeneration", pauseObservedGen, "currentPhase", bs.Status.Phase)
			result, err := r.handleResume(ctx, bs)
			return result, true, err
		}
		// No pause intent — skip the dedicated ACK API call. The normal flow's
		// persistRuntimeView will update PauseObservedGeneration in its status patch.
		log.Info("Dispatch: no pause intent, deferring ACK to status patch", "generation", generation, "pauseObservedGeneration", pauseObservedGen)
		return ctrl.Result{}, false, nil
	}

	return ctrl.Result{}, false, nil
}

// handlePause implements the pause flow:
// 1. ACK (pauseObservedGeneration + phase=Pausing)
// 2. Stop task-executor tasks, if any, while keeping the source Pod allocated
// 3. Create SandboxSnapshot child resource
func (r *BatchSandboxReconciler) handlePause(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// The pause snapshot format records one source pod's container images, so this
	// controller only supports rootfs pause/resume for single-replica sandboxes.
	if bs.Spec.Replicas == nil || *bs.Spec.Replicas != supportedPauseReplicas {
		msg := unsupportedPauseReplicasMessage(bs.Spec.Replicas)
		log.Info("Rejecting pause for unsupported replica count", "message", msg)
		phase := bs.Status.Phase
		if phase == "" {
			phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
		}
		if err := r.ackPauseWithPhase(ctx, bs, phase, ""); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionPauseFailed, sandboxv1alpha1.ConditionTrue, "UnsupportedReplicas", msg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	snapshotName := internalPauseSnapshotName(bs.Name)
	err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: snapshotName}, snapshot)
	if err == nil && snapshot.DeletionTimestamp != nil {
		log.Info("Waiting for stale SandboxSnapshot deletion before retrying pause", "snapshot", snapshotName)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err == nil && (snapshot.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseFailed || snapshot.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseSucceed) {
		log.Info("Deleting terminal SandboxSnapshot for retry", "snapshot", snapshotName, "phase", snapshot.Status.Phase)
		if err := r.Delete(ctx, snapshot); err != nil && !errors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err != nil && !errors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionPauseFailed, sandboxv1alpha1.ConditionFalse, "", "")

	if err := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePausing, ""); err != nil {
		return ctrl.Result{}, err
	}

	if errors.IsNotFound(err) {
		if created, err := r.ensureInternalPauseSnapshot(ctx, bs, snapshotName); err != nil {
			return ctrl.Result{}, err
		} else if !created {
			log.Info("Waiting for task cleanup before creating SandboxSnapshot", "snapshot", snapshotName)
		}
	}

	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *BatchSandboxReconciler) ensureInternalPauseSnapshot(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, snapshotName string) (bool, error) {
	log := logf.FromContext(ctx)

	tasksStopped, err := r.stopTasksBeforePause(ctx, bs)
	if err != nil {
		return false, err
	}
	if !tasksStopped {
		return false, nil
	}

	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: bs.Namespace,
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: bs.Name,
		},
	}
	if err := controllerutil.SetControllerReference(bs, snapshot, r.Scheme); err != nil {
		return false, err
	}
	if err := r.Create(ctx, snapshot); err != nil {
		if errors.IsAlreadyExists(err) {
			return true, nil
		}
		return false, err
	}
	log.Info("Created SandboxSnapshot", "snapshot", snapshotName)
	return true, nil
}

func (r *BatchSandboxReconciler) stopTasksBeforePause(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (bool, error) {
	log := logf.FromContext(ctx)
	taskStrategy := strategy.NewTaskSchedulingStrategy(bs)
	if !taskStrategy.NeedTaskScheduling() {
		return true, nil
	}

	poolStrategy := strategy.NewPoolStrategy(bs)
	pods, err := r.listPods(ctx, poolStrategy, bs)
	if err != nil {
		return false, err
	}
	sch, err := r.getTaskScheduler(ctx, bs, pods)
	if err != nil {
		return false, err
	}

	stoppingTasks := sch.StopTask()
	if len(stoppingTasks) > 0 {
		log.Info("Stopping tasks before pause", "count", len(stoppingTasks))
	}

	if err := sch.Schedule(); err != nil {
		return false, fmt.Errorf("failed to stop tasks before pause: %w", err)
	}
	unfinishedTasks := r.getTasksCleanupUnfinished(bs, sch)
	if len(unfinishedTasks) > 0 {
		log.Info("Task cleanup before pause is unfinished", "unfinishedCount", len(unfinishedTasks))
		return false, nil
	}
	log.Info("Task cleanup before pause is finished")
	return true, nil
}

// handleResume implements the resume flow:
// 1. ACK (pauseObservedGeneration + phase=Resuming)
// 2. Requeue so a subsequent pass can consume the snapshot result
func (r *BatchSandboxReconciler) handleResume(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	log.Info("ACK Resuming phase")
	if err := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseResuming, ""); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// syncPauseOrClear waits for the internal pause snapshot to finish and transitions the
// BatchSandbox into Paused or a retryable/terminal failure state.
func (r *BatchSandboxReconciler) syncPauseOrClear(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: internalPauseSnapshotName(bs.Name)}, snapshot)
	if errors.IsNotFound(err) {
		snapshotName := internalPauseSnapshotName(bs.Name)
		if created, createErr := r.ensureInternalPauseSnapshot(ctx, bs, snapshotName); createErr != nil {
			return ctrl.Result{}, createErr
		} else if !created {
			log.Info("SandboxSnapshot not created yet; waiting for task cleanup", "snapshot", snapshotName)
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	switch snapshot.Status.Phase {
	case sandboxv1alpha1.SandboxSnapshotPhaseSucceed:
		log.Info("SandboxSnapshot Succeed, completing pause")
		if err := r.completePause(ctx, bs); err != nil {
			if stderrors.Is(err, errNoActivePoolPodsForPause) {
				log.Info("No active pool pods left to complete pause; transitioning sandbox to Failed", "error", err.Error())
				r.deleteTaskScheduler(ctx, bs)
				if ackErr := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseFailed, ""); ackErr != nil {
					return ctrl.Result{}, ackErr
				}
				if condErr := r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionPauseFailed, sandboxv1alpha1.ConditionTrue, "PodNotFound", err.Error()); condErr != nil {
					return ctrl.Result{}, condErr
				}
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	case sandboxv1alpha1.SandboxSnapshotPhaseFailed:
		msg := snapshotFailureMessage(snapshot)
		log.Info("SandboxSnapshot Failed", "message", msg)

		// The pause attempt stopped the tasks and left the scheduler marking the
		// live Pods as released. The sandbox keeps running after a failed pause, so
		// discard that scheduler; otherwise the next reconcile would release the
		// still-live Pods back to their Pool.
		r.deleteTaskScheduler(ctx, bs)

		phase := sandboxv1alpha1.BatchSandboxPhaseSucceed
		reason := "SnapshotFailed"
		if _, podErr := r.findPodForSandbox(ctx, bs); podErr != nil {
			phase = sandboxv1alpha1.BatchSandboxPhaseFailed
			reason = "PodNotFound"
		}

		// Once we leave Pausing, reconciliation no longer visits this snapshot.
		// Publish PauseFailed with the phase so the server can retry the pause.
		// This intentionally diverges from the RetryOnConflict helpers above:
		// a status write conflict returns to controller-runtime and the fresh
		// reconcile recomputes the pod check instead of retrying in place.
		// PauseObservedGeneration is the generation that informed this decision;
		// Status().Update carries that same version, so a conflict cannot leave
		// the acknowledgement ahead of the observed spec.
		updated := bs.DeepCopy()
		updated.Status.Phase = phase
		updated.Status.PauseObservedGeneration = bs.Generation
		applyBatchSandboxPhaseConditions(&updated.Status)
		setConditionInStatus(&updated.Status, sandboxv1alpha1.BatchSandboxConditionPauseFailed, sandboxv1alpha1.ConditionTrue, reason, msg)
		if err := r.Status().Update(ctx, updated); err != nil {
			return ctrl.Result{}, fmt.Errorf("record pause failure: %w", err)
		}
		r.StatusRVExpectation.Expect(updated)
		bs.Status = updated.Status
		return ctrl.Result{}, nil
	case sandboxv1alpha1.SandboxSnapshotPhasePending, sandboxv1alpha1.SandboxSnapshotPhaseCommitting:
		log.Info("SandboxSnapshot in progress", "phase", snapshot.Status.Phase)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	default:
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
}

// completePause finalizes the pause operation:
//  1. Normal mode: delete all Pods (cascade via OwnerRef)
//  2. Pool mode: solidify the source Pod template and clear poolRef. Pool Controller GC
//     then releases and deletes the old allocated pool Pod.
//  3. Set phase=Paused only after pod deletion/release is accepted.
//  4. spec.pause remains unchanged; the next external request (or server retry bridge)
//     is responsible for changing it.
func (r *BatchSandboxReconciler) completePause(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) error {
	log := logf.FromContext(ctx)
	poolStrategy := strategy.NewPoolStrategy(bs)
	wasPooled := poolStrategy.IsPooledMode()

	if wasPooled {
		latestBS := &sandboxv1alpha1.BatchSandbox{}
		if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latestBS); err != nil {
			return err
		}
		if bs.UID != "" && latestBS.UID != bs.UID {
			return fmt.Errorf("BatchSandbox %s/%s UID changed during pause", bs.Namespace, bs.Name)
		}
		if !latestBS.DeletionTimestamp.IsZero() {
			return fmt.Errorf("BatchSandbox %s/%s is terminating during pause", bs.Namespace, bs.Name)
		}

		if !strategy.NewPoolStrategy(latestBS).IsPooledMode() {
			bs.ObjectMeta = latestBS.ObjectMeta
			bs.Spec = latestBS.Spec
		} else {
			activeNames, err := activePoolPodNamesForPause(latestBS)
			if err != nil {
				return err
			}
			activePods := make([]*corev1.Pod, 0, len(activeNames))
			for _, name := range activeNames {
				pod := &corev1.Pod{}
				if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: latestBS.Namespace, Name: name}, pod); err != nil {
					if errors.IsNotFound(err) {
						continue
					}
					return err
				}
				if _, ok := podMatchesPoolRef(pod, latestBS.Spec.PoolRef); !ok {
					continue
				}
				activePods = append(activePods, pod)
			}
			if len(activePods) == 0 {
				return fmt.Errorf("%w %s/%s", errNoActivePoolPodsForPause, latestBS.Namespace, latestBS.Name)
			}

			templateSource := activePods[0]
			for _, pod := range activePods {
				if pod.DeletionTimestamp.IsZero() {
					templateSource = pod
					break
				}
			}
			pooledTemplate := sourcePodTemplateForPause(templateSource)
			if err := r.markPoolPodsForEviction(ctx, latestBS, activePods); err != nil {
				return err
			}
			checkedSet := sets.New(activeNames...)

			firstAttempt := true
			if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				var latest *sandboxv1alpha1.BatchSandbox
				if firstAttempt && latestBS.ResourceVersion != "" {
					firstAttempt = false
					latest = latestBS.DeepCopy()
				} else {
					firstAttempt = false
					latest = &sandboxv1alpha1.BatchSandbox{}
					if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: latestBS.Namespace, Name: latestBS.Name}, latest); err != nil {
						return err
					}
					if latestBS.UID != "" && latest.UID != latestBS.UID {
						return fmt.Errorf("BatchSandbox %s/%s UID changed before detach", latestBS.Namespace, latestBS.Name)
					}
					if !latest.DeletionTimestamp.IsZero() {
						return fmt.Errorf("BatchSandbox %s/%s is terminating before detach", latestBS.Namespace, latestBS.Name)
					}
					if !strategy.NewPoolStrategy(latest).IsPooledMode() {
						return nil
					}
					if latest.Spec.PoolRef != latestBS.Spec.PoolRef {
						return fmt.Errorf("BatchSandbox %s/%s poolRef changed from %q to %q", latestBS.Namespace, latestBS.Name, latestBS.Spec.PoolRef, latest.Spec.PoolRef)
					}
					currentActive, err := activePoolPodNamesForPause(latest)
					if err != nil {
						return err
					}
					for _, name := range currentActive {
						if !checkedSet.Has(name) {
							return fmt.Errorf("BatchSandbox %s/%s gained unlabelled pool pod %s before detach", latestBS.Namespace, latestBS.Name, name)
						}
					}
				}
				base := latest.DeepCopy()
				latest.Spec.Template = pooledTemplate.DeepCopy()
				latest.Spec.PoolRef = ""
				controllerutil.RemoveFinalizer(latest, finalizerPoolAllocation)
				clearPoolAllocationAnnotations(latest.Annotations)
				return r.Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
			}); err != nil {
				return err
			}
			bs.Spec.Template = pooledTemplate.DeepCopy()
			bs.Spec.PoolRef = ""
			controllerutil.RemoveFinalizer(bs, finalizerPoolAllocation)
			clearPoolAllocationAnnotations(bs.Annotations)
			log.Info("Detached pooled BatchSandbox after pause", "sourcePod", templateSource.Name)
		}
	}

	controllerKey := controllerutils.GetControllerKey(bs)
	batchSandboxScaleExpectations.DeleteExpectations(controllerKey)
	log.Info("Cleared scale expectations before pod deletion", "controllerKey", controllerKey)

	if !wasPooled {
		pods, err := r.listPods(ctx, poolStrategy, bs)
		if err != nil {
			return err
		}
		for _, pod := range pods {
			if err := r.Delete(ctx, pod); err != nil && !errors.IsNotFound(err) {
				log.Error(err, "Failed to delete pod during pause", "pod", pod.Name)
				return err
			}
			log.Info("Deleted pod during pause", "pod", pod.Name)
		}
	}

	r.deleteTaskScheduler(ctx, bs)

	var latest *sandboxv1alpha1.BatchSandbox
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest = &sandboxv1alpha1.BatchSandbox{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latest); err != nil {
			return err
		}
		latest.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePaused
		// Pool pause rewrites spec.template and clears spec.poolRef, which advances generation.
		// Acknowledge that controller-owned spec change only while pause is still requested,
		// so spec.pause=true is not replayed and a queued resume request is still observed.
		if latest.Spec.Pause != nil && *latest.Spec.Pause {
			latest.Status.PauseObservedGeneration = latest.Generation
		}
		applyBatchSandboxPhaseConditions(&latest.Status)
		return r.Status().Update(ctx, latest)
	}); err != nil {
		return err
	}
	r.StatusRVExpectation.Expect(latest)

	return nil
}

// continueResume continues the resume flow:
//  1. Read SandboxSnapshot status for image URIs
//  2. Replace template container images
//  3. Pool mode: clear poolRef
//  4. Leave spec.pause and spec.replicas untouched; normal reconciliation recreates
//     the single supported runtime replica from the rewritten template.
func (r *BatchSandboxReconciler) continueResume(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: internalPauseSnapshotName(bs.Name)}, snapshot); err != nil {
		if errors.IsNotFound(err) {
			readyPodExists, readyErr := r.hasReadyResumePod(ctx, bs)
			if readyErr != nil {
				return ctrl.Result{}, readyErr
			}
			if readyPodExists {
				log.Info("SandboxSnapshot missing for resume, but a ready pod already exists; treating resume as complete")
				_ = r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseSucceed, "")
				_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionFalse, "", "")
				_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
				return ctrl.Result{}, nil
			}
			log.Info("SandboxSnapshot not found for resume, rolling back to Paused")
			_ = r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePaused, "")
			_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "SnapshotNotFound", "SandboxSnapshot not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if snapshot.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed {
		msg := fmt.Sprintf("snapshot not ready: phase=%s", snapshot.Status.Phase)
		log.Error(nil, msg)
		_ = r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePaused, "")
		_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "SnapshotNotReady", msg)
		return ctrl.Result{}, nil
	}

	imageMap := make(map[string]string)
	for _, c := range snapshot.Status.Containers {
		if snapshot.Status.Format == "" && c.ImageDigest == "" {
			// Snapshots created before format/digest publication are kept
			// restorable for compatibility. New snapshots always use digests.
			imageMap[c.ContainerName] = c.ImageURI
			continue
		}
		immutableImage, err := snapshotcontract.ImmutableImageReference(c.ImageURI, c.ImageDigest)
		if err != nil {
			msg := fmt.Sprintf("invalid immutable snapshot image for container %s: %v", c.ContainerName, err)
			_ = r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePaused, "")
			_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "InvalidSnapshotImage", msg)
			return ctrl.Result{}, nil
		}
		imageMap[c.ContainerName] = immutableImage
	}
	if bs.Spec.Template == nil && strategy.NewPoolStrategy(bs).IsPooledMode() {
		const msg = "Cannot resume: pooled sandbox has no concrete pod template"
		if err := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseFailed, ""); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "NoTemplate", msg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	if snapshot.Status.Format == sandboxv1alpha1.SandboxSnapshotFormatQEMUV1 {
		if bs.Spec.Template == nil {
			msg := "qemu-v1 restore requires a concrete pod template"
			_ = r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePaused, "")
			_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "InvalidQEMURestore", msg)
			return ctrl.Result{}, nil
		}
		if err := injectQEMURestore(bs.Spec.Template.DeepCopy(), snapshot); err != nil {
			msg := fmt.Sprintf("invalid QEMU restore plan: %v", err)
			_ = r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePaused, "")
			_ = r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "InvalidQEMURestore", msg)
			return ctrl.Result{}, nil
		}
	}

	var patched *sandboxv1alpha1.BatchSandbox
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.BatchSandbox{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latest); err != nil {
			return err
		}
		patch := client.MergeFrom(latest.DeepCopy())

		if latest.Spec.Template != nil {
			for i := range latest.Spec.Template.Spec.Containers {
				if img, ok := imageMap[latest.Spec.Template.Spec.Containers[i].Name]; ok {
					latest.Spec.Template.Spec.Containers[i].Image = img
				}
			}
			if err := injectQEMURestore(latest.Spec.Template, snapshot); err != nil {
				return err
			}
			ensureImagePullSecret(latest.Spec.Template, r.ResumePullSecret)
		}

		if latest.Spec.Template == nil && latest.Spec.PoolRef != "" {
			return errMissingTemplateForResume
		}
		if latest.Spec.PoolRef != "" {
			latest.Spec.PoolRef = ""
			controllerutil.RemoveFinalizer(latest, finalizerPoolAllocation)
			clearPoolAllocationAnnotations(latest.Annotations)
		}

		if err := r.Patch(ctx, latest, patch); err != nil {
			return err
		}
		patched = latest.DeepCopy()
		return nil
	}); err != nil {
		if stderrors.Is(err, errMissingTemplateForResume) {
			const msg = "Cannot resume: pooled sandbox has no concrete pod template"
			if ackErr := r.ackPauseWithPhase(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseFailed, ""); ackErr != nil {
				return ctrl.Result{}, ackErr
			}
			if condErr := r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "NoTemplate", msg); condErr != nil {
				return ctrl.Result{}, condErr
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if patched != nil {
		bs.ObjectMeta = patched.ObjectMeta
		bs.Spec = patched.Spec
	}

	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func injectQEMURestore(template *corev1.PodTemplateSpec, snapshotObject *sandboxv1alpha1.SandboxSnapshot) error {
	if snapshotObject.Status.Format == "" || snapshotObject.Status.Format == sandboxv1alpha1.SandboxSnapshotFormatRootfsV1 {
		return nil
	}
	if snapshotObject.Status.Format != sandboxv1alpha1.SandboxSnapshotFormatQEMUV1 {
		return fmt.Errorf("unsupported snapshot format %q", snapshotObject.Status.Format)
	}
	vm := snapshotObject.Status.VirtualMachine
	if vm == nil {
		return fmt.Errorf("qemu-v1 snapshot has no virtualMachine result")
	}
	immutableImage, err := snapshotcontract.ImmutableImageReference(vm.ImageURI, vm.ImageDigest)
	if err != nil {
		return fmt.Errorf("invalid immutable VM state image: %w", err)
	}
	manifest := snapshotcontract.VMStateManifest{
		FormatVersion: snapshotcontract.VMStateFormatVersion1,
		PayloadDigest: vm.PayloadDigest,
		PayloadSize:   vm.SizeBytes,
		Compression:   vm.Compression,
		Compatibility: snapshotcontract.QEMUCompatibility{
			Architecture:      vm.Compatibility.Architecture,
			QEMUVersion:       vm.Compatibility.QEMUVersion,
			MachineType:       vm.Compatibility.MachineType,
			CPUModel:          vm.Compatibility.CPUModel,
			VCPUs:             vm.Compatibility.VCPUs,
			MemoryBytes:       vm.Compatibility.MemoryBytes,
			QEMUConfigDigest:  vm.Compatibility.QEMUConfigDigest,
			RequiredNodeClass: vm.Compatibility.RequiredNodeClass,
		},
	}
	if err := manifest.Validate(); err != nil {
		return fmt.Errorf("invalid VM state manifest summary: %w", err)
	}
	if _, err := snapshotcontract.ParseSHA256Digest(vm.ManifestDigest); err != nil {
		return fmt.Errorf("invalid VM state manifest digest: %w", err)
	}
	qemuContainerName := template.Annotations[snapshotcontract.AnnotationQEMUContainer]
	if qemuContainerName == "" {
		return fmt.Errorf("QEMU restore template is missing annotation %q", snapshotcontract.AnnotationQEMUContainer)
	}
	containerIndex := -1
	for i := range template.Spec.Containers {
		if template.Spec.Containers[i].Name == qemuContainerName {
			containerIndex = i
			break
		}
	}
	if containerIndex < 0 {
		return fmt.Errorf("QEMU restore container %q does not exist", qemuContainerName)
	}

	volumeSizeLimit := vmStateRestoreStorageSize(vm.SizeBytes)
	if err := ensureVMStateVolume(&template.Spec, volumeSizeLimit); err != nil {
		return err
	}
	target := &template.Spec.Containers[containerIndex]
	if err := ensureVMStateMount(target); err != nil {
		return err
	}
	setContainerEnv(target, "OPENSANDBOX_RESTORE_MODE", snapshotcontract.VMStateFormatVersion1)
	setContainerEnv(target, "OPENSANDBOX_VMSTATE_DIR", vmStateRestoreMountPath)

	restoreInit := corev1.Container{
		Name:            vmStateRestoreInitName,
		Image:           immutableImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/usr/local/bin/vmstate-loader"},
		Args: []string{
			"restore",
			"--source", "/opensandbox/checkpoint",
			"--target", vmStateRestoreMountPath,
			"--manifest-digest", vm.ManifestDigest,
		},
		VolumeMounts: []corev1.VolumeMount{{Name: vmStateRestoreVolumeName, MountPath: vmStateRestoreMountPath}},
		// Reserve ephemeral storage for the copied VM state payload so the
		// scheduler only places resumed Pods on nodes with enough local disk.
		Resources: mergeResourceRequirements(corev1.ResourceRequirements{}, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: volumeSizeLimit.DeepCopy()},
			Limits:   corev1.ResourceList{corev1.ResourceEphemeralStorage: volumeSizeLimit.DeepCopy()},
		}),
		SecurityContext: &corev1.SecurityContext{
			RunAsUser: ptr.To(int64(0)),
			// The init container runs as root even when the source Pod template
			// sets pod-level runAsNonRoot, so override the inherited value.
			RunAsNonRoot:             ptr.To(false),
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
	initIndex := -1
	for i := range template.Spec.InitContainers {
		if template.Spec.InitContainers[i].Name == vmStateRestoreInitName {
			initIndex = i
			break
		}
	}
	if initIndex < 0 {
		// Kubernetes executes init containers in list order, so this preserves all
		// user init containers and runs VM state restore last.
		template.Spec.InitContainers = append(template.Spec.InitContainers, restoreInit)
	} else {
		template.Spec.InitContainers[initIndex] = restoreInit
	}

	if vm.Compatibility.RequiredNodeClass != "" {
		if template.Spec.NodeSelector == nil {
			template.Spec.NodeSelector = make(map[string]string)
		}
		if existing := template.Spec.NodeSelector[snapshotcontract.LabelQEMUNodeClass]; existing != "" && existing != vm.Compatibility.RequiredNodeClass {
			return fmt.Errorf("QEMU node class %q conflicts with template selector %q", vm.Compatibility.RequiredNodeClass, existing)
		}
		template.Spec.NodeSelector[snapshotcontract.LabelQEMUNodeClass] = vm.Compatibility.RequiredNodeClass
	}
	return nil
}

func ensureVMStateVolume(spec *corev1.PodSpec, sizeLimit resource.Quantity) error {
	for i := range spec.Volumes {
		if spec.Volumes[i].Name != vmStateRestoreVolumeName {
			continue
		}
		if spec.Volumes[i].EmptyDir == nil {
			return fmt.Errorf("reserved VM state restore volume %q is not an emptyDir", vmStateRestoreVolumeName)
		}
		spec.Volumes[i].EmptyDir.SizeLimit = ptr.To(sizeLimit.DeepCopy())
		return nil
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name: vmStateRestoreVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			SizeLimit: ptr.To(sizeLimit.DeepCopy()),
		}},
	})
	return nil
}

// vmStateRestoreStorageSize sizes the restore emptyDir and the init container's
// ephemeral storage. It covers the compressed payload recorded in the snapshot
// plus headroom for the manifest and the copied vmstate-loader binary.
func vmStateRestoreStorageSize(payloadSize int64) resource.Quantity {
	if payloadSize < 0 {
		payloadSize = 0
	}
	return *resource.NewQuantity(payloadSize+vmStateRestoreHeadroomBytes, resource.BinarySI)
}

func ensureVMStateMount(container *corev1.Container) error {
	for i := range container.VolumeMounts {
		mount := &container.VolumeMounts[i]
		if mount.Name == vmStateRestoreVolumeName {
			if mount.MountPath != vmStateRestoreMountPath {
				return fmt.Errorf("reserved VM state volume is already mounted at %q", mount.MountPath)
			}
			return nil
		}
		if mount.MountPath == vmStateRestoreMountPath {
			return fmt.Errorf("VM state restore path %q is already used by volume %q", vmStateRestoreMountPath, mount.Name)
		}
	}
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: vmStateRestoreVolumeName, MountPath: vmStateRestoreMountPath})
	return nil
}

func setContainerEnv(container *corev1.Container, name, value string) {
	for i := range container.Env {
		if container.Env[i].Name == name {
			container.Env[i].Value = value
			container.Env[i].ValueFrom = nil
			return
		}
	}
	container.Env = append(container.Env, corev1.EnvVar{Name: name, Value: value})
}

func (r *BatchSandboxReconciler) ackPauseWithPhase(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, phase sandboxv1alpha1.BatchSandboxPhase, _ string) error {
	applyAck := func(obj *sandboxv1alpha1.BatchSandbox) {
		obj.Status.PauseObservedGeneration = obj.Generation
		obj.Status.Phase = phase
		if phase == sandboxv1alpha1.BatchSandboxPhaseResuming {
			// Clear a previous failure atomically with the new resume attempt.
			setConditionInStatus(&obj.Status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionFalse, "", "")
		}
		applyBatchSandboxPhaseConditions(&obj.Status)
	}
	var latest *sandboxv1alpha1.BatchSandbox
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest = &sandboxv1alpha1.BatchSandbox{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latest); err != nil {
			return err
		}
		applyAck(latest)
		return r.Status().Update(ctx, latest)
	}); err != nil {
		return err
	}
	r.StatusRVExpectation.Expect(latest)
	applyAck(bs)
	return nil
}

// findPodForSandbox finds an active Pod associated with a BatchSandbox.
func (r *BatchSandboxReconciler) findPodForSandbox(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (*corev1.Pod, error) {
	poolStrategy := strategy.NewPoolStrategy(bs)
	if poolStrategy.IsPooledMode() {
		latestBS := &sandboxv1alpha1.BatchSandbox{}
		if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latestBS); err != nil {
			return nil, err
		}
		activeNames, err := activePoolPodNamesForPause(latestBS)
		if err != nil {
			return nil, err
		}
		for _, name := range activeNames {
			pod := &corev1.Pod{}
			if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: latestBS.Namespace, Name: name}, pod); err != nil {
				if errors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			if !pod.DeletionTimestamp.IsZero() {
				continue
			}
			if _, ok := podMatchesPoolRef(pod, latestBS.Spec.PoolRef); !ok {
				continue
			}
			return pod, nil
		}
		return nil, fmt.Errorf("no pods found for BatchSandbox %s/%s", bs.Namespace, bs.Name)
	}
	pods, err := r.listPods(ctx, poolStrategy, bs)
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		if pod != nil && pod.DeletionTimestamp.IsZero() {
			return pod, nil
		}
	}
	return nil, fmt.Errorf("no pods found for BatchSandbox %s/%s", bs.Namespace, bs.Name)
}

func (r *BatchSandboxReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// activePoolPodNamesForPause returns the ordered, deduplicated Pod names still
// owned by bs, excluding Pods currently being released (annoAllocReleaseKey) or
// already returned to the pool (annoAllocReleasedKey), and verifies poolRef.
func activePoolPodNamesForPause(bs *sandboxv1alpha1.BatchSandbox) ([]string, error) {
	alloc, err := parseSandboxAllocation(bs)
	if err != nil {
		return nil, err
	}
	if alloc.PoolRef != "" && alloc.PoolRef != bs.Spec.PoolRef {
		return nil, fmt.Errorf("allocation poolRef %q does not match BatchSandbox %s/%s poolRef %q", alloc.PoolRef, bs.Namespace, bs.Name, bs.Spec.PoolRef)
	}
	release, err := parseSandboxReleased(bs)
	if err != nil {
		return nil, err
	}
	released, err := parseSandboxAllocationReleased(bs)
	if err != nil {
		return nil, err
	}
	excluded := sets.New(release.Pods...)
	excluded.Insert(released.Pods...)
	seen := make(sets.Set[string], len(alloc.Pods))
	active := make([]string, 0, len(alloc.Pods))
	for _, name := range alloc.Pods {
		if name == "" || excluded.Has(name) || seen.Has(name) {
			continue
		}
		seen.Insert(name)
		active = append(active, name)
	}
	return active, nil
}

// markPoolPodsForEviction labels detached pool Pods for eviction before clearing
// poolRef so a controller restart cannot return dirty/frozen Pods to the pool.
// Before patching each Pod, it revalidates live BatchSandbox ownership via APIReader.
func (r *BatchSandboxReconciler) markPoolPodsForEviction(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod) error {
	for _, pod := range pods {
		if pod == nil || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			currentBS := &sandboxv1alpha1.BatchSandbox{}
			if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, currentBS); err != nil {
				return err
			}
			if bs.UID != "" && currentBS.UID != bs.UID {
				return fmt.Errorf("BatchSandbox %s/%s UID changed before labeling pod %s", bs.Namespace, bs.Name, pod.Name)
			}
			if !currentBS.DeletionTimestamp.IsZero() {
				return fmt.Errorf("BatchSandbox %s/%s is terminating before labeling pod %s", bs.Namespace, bs.Name, pod.Name)
			}
			if !strategy.NewPoolStrategy(currentBS).IsPooledMode() || currentBS.Spec.PoolRef != bs.Spec.PoolRef {
				return fmt.Errorf("BatchSandbox %s/%s poolRef changed before labeling pod %s", bs.Namespace, bs.Name, pod.Name)
			}
			currentActive, err := activePoolPodNamesForPause(currentBS)
			if err != nil {
				return err
			}
			if !sets.New(currentActive...).Has(pod.Name) {
				return fmt.Errorf("pod %s is no longer actively allocated to BatchSandbox %s/%s", pod.Name, bs.Namespace, bs.Name)
			}

			latest := &corev1.Pod{}
			if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, latest); err != nil {
				return client.IgnoreNotFound(err)
			}
			if !latest.DeletionTimestamp.IsZero() {
				return nil
			}
			if podPool, ok := podMatchesPoolRef(latest, currentBS.Spec.PoolRef); !ok {
				return fmt.Errorf("pod %s/%s belongs to pool %q (label %q), expected %q", latest.Namespace, latest.Name, podPool, latest.Labels[labelPoolName], currentBS.Spec.PoolRef)
			}
			if _, ok := latest.Labels[eviction.LabelEvict]; ok {
				return nil
			}
			base := latest.DeepCopy()
			if latest.Labels == nil {
				latest.Labels = make(map[string]string)
			}
			latest.Labels[eviction.LabelEvict] = "true"
			return r.Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		}); err != nil {
			return err
		}
	}
	return nil
}

func clearPoolAllocationAnnotations(annotations map[string]string) {
	if annotations == nil {
		return
	}
	delete(annotations, annoAllocStatusKey)
	delete(annotations, annoAllocReleaseKey)
	delete(annotations, annoAllocReleasedKey)
}

func (r *BatchSandboxReconciler) setCondition(
	ctx context.Context,
	bs *sandboxv1alpha1.BatchSandbox,
	conditionType sandboxv1alpha1.BatchSandboxConditionType,
	status string,
	reason string,
	message string,
) error {
	var latest *sandboxv1alpha1.BatchSandbox
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest = &sandboxv1alpha1.BatchSandbox{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latest); err != nil {
			return err
		}

		var conditions []sandboxv1alpha1.BatchSandboxCondition
		found := false
		for _, c := range latest.Status.Conditions {
			if c.Type == conditionType {
				if status == sandboxv1alpha1.ConditionFalse {
					continue
				}
				c.Status = status
				c.Reason = reason
				c.Message = message
				c.LastTransitionTime = ptr.To(metav1.Now())
				found = true
			}
			conditions = append(conditions, c)
		}

		if !found && status == sandboxv1alpha1.ConditionTrue {
			conditions = append(conditions, sandboxv1alpha1.BatchSandboxCondition{
				Type:               conditionType,
				Status:             status,
				Reason:             reason,
				Message:            message,
				LastTransitionTime: ptr.To(metav1.Now()),
			})
		}

		latest.Status.Conditions = conditions
		return r.Status().Update(ctx, latest)
	}); err != nil {
		return err
	}
	r.StatusRVExpectation.Expect(latest)
	return nil
}

func podMatchesPoolRef(pod *corev1.Pod, expectedPoolRef string) (string, bool) {
	if expectedPoolRef == "" {
		return "", false
	}
	resolved := poolNameForPod(pod)
	return resolved, resolved != "" && resolved == expectedPoolRef
}
