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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)

type runtimeView struct {
	status          *sandboxv1alpha1.BatchSandboxStatus
	endpointIPs     []string
	resumeCompleted bool
}

const (
	terminalPodFailedReason           = "PodFailed"
	terminalPodDisruptedReason        = "PodDisrupted"
	terminalContainerFailedReason     = "ContainerFailed"
	terminalInitContainerFailedReason = "InitContainerFailed"
	containerCompletedReason          = "Completed"
)

func setConditionInStatus(
	status *sandboxv1alpha1.BatchSandboxStatus,
	conditionType sandboxv1alpha1.BatchSandboxConditionType,
	conditionStatus string,
	reason string,
	message string,
) {
	filtered := make([]sandboxv1alpha1.BatchSandboxCondition, 0, len(status.Conditions))
	found := false
	for _, cond := range status.Conditions {
		if cond.Type != conditionType {
			filtered = append(filtered, cond)
			continue
		}
		found = true
		if conditionStatus == sandboxv1alpha1.ConditionFalse {
			continue
		}
		if cond.Status == conditionStatus && cond.Reason == reason && cond.Message == message {
			filtered = append(filtered, cond)
			continue
		}
		cond.Status = conditionStatus
		cond.Reason = reason
		cond.Message = message
		cond.LastTransitionTime = ptr.To(metav1.Now())
		filtered = append(filtered, cond)
	}
	if !found && conditionStatus == sandboxv1alpha1.ConditionTrue {
		filtered = append(filtered, sandboxv1alpha1.BatchSandboxCondition{
			Type:               conditionType,
			Status:             conditionStatus,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: ptr.To(metav1.Now()),
		})
	}
	status.Conditions = filtered
}

// recordCompletedReadyCondition upserts the Ready condition as False with
// reason=Completed and the completion detail (pod, container, exit code,
// finishedAt) in the message. Unlike setConditionInStatus — which represents
// False by removing the condition — completion must stay legible on the object:
// it is the only exit-code observability a retained terminal sandbox carries.
// applyBatchSandboxPhaseConditions deliberately leaves Ready untouched for the
// Completed phase so the detail survives later reconciles.
func recordCompletedReadyCondition(status *sandboxv1alpha1.BatchSandboxStatus, message string) {
	updated := sandboxv1alpha1.BatchSandboxCondition{
		Type:               sandboxv1alpha1.BatchSandboxConditionReady,
		Status:             sandboxv1alpha1.ConditionFalse,
		Reason:             containerCompletedReason,
		Message:            message,
		LastTransitionTime: ptr.To(metav1.Now()),
	}
	for i := range status.Conditions {
		if status.Conditions[i].Type == sandboxv1alpha1.BatchSandboxConditionReady {
			status.Conditions[i] = updated
			return
		}
	}
	status.Conditions = append(status.Conditions, updated)
}

// imagePullRank orders the kubelet's image pull failure reasons: 0 for anything
// else, 1 while it backs off between attempts, 2 for a failed attempt, which is
// the one that carries the registry's error.
func imagePullRank(reason string) int {
	switch reason {
	case "ImagePullBackOff":
		return 1
	case "ErrImagePull":
		return 2
	default:
		return 0
	}
}

// applyImagePullProgress reports a Pending sandbox whose container cannot pull
// its image, through the Progressing condition. It is a progress report, not a
// failure: a registry error or a missing image can recover, so the phase stays
// Pending and the sandbox is never made terminal.
//
// The report only ever moves up (ImagePullBackOff, then ErrImagePull) and then
// holds, so a pull that keeps failing costs at most two status writes. While
// the kubelet re-runs init containers it reports PodInitializing for every
// container, which says nothing about the pull, so that does not clear it
// either. It clears once no container, init or regular, is waiting on a pull or
// on init containers, which means the image was pulled, or when the sandbox
// leaves Pending. previous is the Progressing condition from before the phase
// conditions were applied, or nil.
func applyImagePullProgress(
	status *sandboxv1alpha1.BatchSandboxStatus,
	previous *sandboxv1alpha1.BatchSandboxCondition,
	pods []*corev1.Pod,
) {
	previousRank := 0
	if previous != nil && previous.Status == sandboxv1alpha1.ConditionTrue {
		previousRank = imagePullRank(previous.Reason)
	}

	waitingOnPull := false
	observedRank := 0
	var observedReason, observedMessage string
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		// Init containers too, as detectProvisioningFailure does: an init image that
		// cannot be pulled leaves every regular container PodInitializing.
		for _, statuses := range [2][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
			for i := range statuses {
				if failure, ok := imagePullWaitingFailure(&statuses[i]); ok {
					waitingOnPull = true
					if rank := imagePullRank(failure.Reason); rank > observedRank {
						observedRank = rank
						observedReason = failure.Reason
						observedMessage = fmt.Sprintf("Pod %s: %s - %s", pod.Name, failure.Reason, failure.Message)
					}
				} else if waiting := statuses[i].State.Waiting; waiting != nil && waiting.Reason == "PodInitializing" {
					waitingOnPull = true
				}
			}
		}
	}

	switch {
	case !waitingOnPull || (previousRank == 0 && observedRank == 0):
		// Nothing to report, or the pull has gone through: the phase conditions stand.
	case observedRank > previousRank:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionTrue, observedReason, observedMessage)
	default:
		// Hold the earlier report as stored, transition time included, so an
		// unchanged status is not patched.
		for i, c := range status.Conditions {
			if c.Type == sandboxv1alpha1.BatchSandboxConditionProgressing {
				status.Conditions[i] = *previous
			}
		}
	}
}

func applyBatchSandboxPhaseConditions(status *sandboxv1alpha1.BatchSandboxStatus) {
	switch status.Phase {
	case sandboxv1alpha1.BatchSandboxPhasePending:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionReady, sandboxv1alpha1.ConditionFalse, "Creating", "Sandbox is being created")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionTrue, "Creating", "Sandbox is being created")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionFalse, "", "")
	case sandboxv1alpha1.BatchSandboxPhaseSucceed:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionReady, sandboxv1alpha1.ConditionTrue, "PodsReady", "Sandbox is running")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionFalse, "", "")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionFalse, "", "")
	case sandboxv1alpha1.BatchSandboxPhasePausing:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionReady, sandboxv1alpha1.ConditionFalse, "PauseInProgress", "Pausing sandbox")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionTrue, "PauseInProgress", "Pausing sandbox")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionFalse, "", "")
	case sandboxv1alpha1.BatchSandboxPhasePaused:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionReady, sandboxv1alpha1.ConditionFalse, "Paused", "Sandbox is paused")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionFalse, "", "")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionTrue, "Paused", "Sandbox is paused")
	case sandboxv1alpha1.BatchSandboxPhaseResuming:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionReady, sandboxv1alpha1.ConditionFalse, "ResumeInProgress", "Resuming sandbox")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionTrue, "ResumeInProgress", "Resuming sandbox")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionFalse, "", "")
	case sandboxv1alpha1.BatchSandboxPhaseFailed:
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionReady, sandboxv1alpha1.ConditionFalse, "Failed", "Sandbox is unavailable")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionFalse, "", "")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionFalse, "", "")
	case sandboxv1alpha1.BatchSandboxPhaseCompleted:
		// Ready is left untouched here: the transition in applySteadyRuntimePhase
		// records the completing container, exit code, and finishedAt in the Ready
		// condition message, and that detail must survive later reconciles.
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionProgressing, sandboxv1alpha1.ConditionFalse, "", "")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPaused, sandboxv1alpha1.ConditionFalse, "", "")
	}
}

func getPodFailureReasonAndMessage(pod *corev1.Pod) (string, string, bool) {
	// Deleting pods no longer contribute new runtime failures, including waiting states.
	if pod.DeletionTimestamp != nil {
		return "", "", false
	}
	if reason, message, failed := getTerminalPodFailureReasonAndMessage(pod); failed {
		return reason, message, true
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting == nil {
			continue
		}
		switch cs.State.Waiting.Reason {
		case "CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError":
			return cs.State.Waiting.Reason, fmt.Sprintf("Pod %s: %s - %s", pod.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message), true
		}
	}
	return "", "", false
}

func getTerminalPodFailureReasonAndMessage(pod *corev1.Pod) (string, string, bool) {
	// Kubernetes may publish a terminal failure while deleting an old runtime pod.
	// Ignore it for new failure attribution; already recorded sandbox failures remain terminal.
	if pod.DeletionTimestamp != nil {
		return "", "", false
	}
	if pod.Status.Phase == corev1.PodFailed {
		for i := range pod.Status.InitContainerStatuses {
			if reason, message, failed := terminatedContainerFailure(pod, &pod.Status.InitContainerStatuses[i], true); failed {
				return reason, message, true
			}
		}
		for i := range pod.Status.ContainerStatuses {
			if reason, message, failed := terminatedContainerFailure(pod, &pod.Status.ContainerStatuses[i], false); failed {
				return reason, message, true
			}
		}

		message := fmt.Sprintf("Pod %s entered Failed phase", pod.Name)
		if pod.Status.Reason != "" {
			message += fmt.Sprintf(" (%s)", pod.Status.Reason)
		}
		if pod.Status.Message != "" {
			message += ": " + pod.Status.Message
		}
		reason, message := withPodDisruption(pod, terminalPodFailedReason, message)
		return reason, message, true
	}

	// A Running pod can be terminal even before Kubernetes flips its phase: when
	// the restart policy is Never and the main container (the first regular
	// container, matching the server-side convention) has already terminated with
	// a non-zero exit code, no restart will bring the sandbox runtime back.
	// This matters for multi-container pods (for example an egress sidecar keeps
	// the pod Running) that would otherwise never reach the PodFailed phase.
	if reason, message, failed := terminatedMainContainerFailure(pod); failed {
		return reason, message, true
	}
	return "", "", false
}

// Ignore restarts and deletion-induced exits so they cannot latch a terminal failure.
func terminatedMainContainerFailure(pod *corev1.Pod) (string, string, bool) {
	if pod.DeletionTimestamp != nil ||
		pod.Spec.RestartPolicy != corev1.RestartPolicyNever ||
		len(pod.Spec.Containers) == 0 {
		return "", "", false
	}
	mainName := pod.Spec.Containers[0].Name
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		if status.Name != mainName {
			continue
		}
		return terminatedContainerFailure(pod, status, false)
	}
	return "", "", false
}

func terminatedContainerFailure(pod *corev1.Pod, status *corev1.ContainerStatus, initContainer bool) (string, string, bool) {
	terminated := status.State.Terminated
	if terminated == nil || terminated.ExitCode == 0 {
		return "", "", false
	}

	reason := terminalContainerFailedReason
	kind := "container"
	if initContainer {
		reason = terminalInitContainerFailedReason
		kind = "init container"
	}
	message := fmt.Sprintf("Pod %s %s %s exited with code %d", pod.Name, kind, status.Name, terminated.ExitCode)
	if terminated.Reason != "" {
		message += fmt.Sprintf(" (%s)", terminated.Reason)
	}
	if terminated.Message != "" {
		message += ": " + terminated.Message
	}
	if pod.Status.Reason != "" {
		message += "; pod reason=" + pod.Status.Reason
	}
	reason, message = withPodDisruption(pod, reason, message)
	return reason, message, true
}

func withPodDisruption(pod *corev1.Pod, reason, message string) (string, string) {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.DisruptionTarget && condition.Status == corev1.ConditionTrue {
			if condition.Reason != "" {
				message += "; disruption=" + condition.Reason
			}
			return terminalPodDisruptedReason, message
		}
	}
	return reason, message
}

// Sidecars can keep a completed Pod Running; use the main container's final exit to avoid regressing to Pending.
// RestartPolicyAlways and deletion-induced exits are not final completions.
func terminatedMainContainerCompletion(pod *corev1.Pod) (string, bool) {
	if pod.DeletionTimestamp != nil ||
		(pod.Spec.RestartPolicy != corev1.RestartPolicyNever &&
			pod.Spec.RestartPolicy != corev1.RestartPolicyOnFailure) ||
		len(pod.Spec.Containers) == 0 {
		return "", false
	}
	mainName := pod.Spec.Containers[0].Name
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		if status.Name != mainName {
			continue
		}
		terminated := status.State.Terminated
		if terminated == nil || terminated.ExitCode != 0 {
			return "", false
		}
		message := fmt.Sprintf("Pod %s container %s exited with code 0", pod.Name, status.Name)
		if !terminated.FinishedAt.IsZero() {
			message += fmt.Sprintf(" at %s", terminated.FinishedAt.UTC().Format(time.RFC3339))
		}
		return message, true
	}
	return "", false
}

// summarizePodCompletions reports whether every observed pod's main container
// completed successfully (with at least one pod observed). With multiple
// replicas a single finished pod must not complete the whole sandbox while its
// siblings are still running or starting. Failure detection always runs first
// (see applySteadyRuntimePhase), so this only classifies workloads with no
// observed failures.
func summarizePodCompletions(pods []*corev1.Pod) (string, bool) {
	if len(pods) == 0 {
		return "", false
	}
	message := ""
	for i, pod := range pods {
		podMessage, completed := terminatedMainContainerCompletion(pod)
		if !completed {
			return "", false
		}
		if i == 0 {
			message = podMessage
		}
	}
	return message, true
}

type podFailureSummary struct {
	observed               int
	failed                 int
	primaryReason          string
	samplePod              string
	sampleDetail           string
	failedPodUIDs          []string
	hasUnidentifiedFailure bool
}

func summarizePodFailures(pods []*corev1.Pod) (podFailureSummary, bool) {
	return summarizePodFailuresWith(pods, getPodFailureReasonAndMessage, true)
}

func summarizeTerminalPodFailures(pods []*corev1.Pod) (podFailureSummary, bool) {
	return summarizePodFailuresWith(pods, getTerminalPodFailureReasonAndMessage, true)
}

func summarizePodFailuresWith(
	pods []*corev1.Pod,
	detectFailure func(*corev1.Pod) (string, string, bool),
	includeSampleDetail bool,
) (podFailureSummary, bool) {
	summary := podFailureSummary{observed: len(pods)}
	reasonCounts := make(map[string]int)
	firstPodByReason := make(map[string]string)
	firstDetailByReason := make(map[string]string)
	failedUIDs := sets.New[string]()
	primaryCount := 0

	for _, pod := range pods {
		reason, message, failed := detectFailure(pod)
		if !failed {
			continue
		}

		summary.failed++
		if pod.UID == "" {
			summary.hasUnidentifiedFailure = true
		} else {
			failedUIDs.Insert(string(pod.UID))
		}
		if _, exists := firstPodByReason[reason]; !exists {
			firstPodByReason[reason] = pod.Name
			firstDetailByReason[reason] = message
		}
		reasonCounts[reason]++
		if reasonCounts[reason] > primaryCount {
			primaryCount = reasonCounts[reason]
			summary.primaryReason = reason
			summary.samplePod = firstPodByReason[reason]
			if includeSampleDetail {
				summary.sampleDetail = firstDetailByReason[reason]
			}
		}
	}

	if !summary.hasUnidentifiedFailure && failedUIDs.Len() > 0 {
		summary.failedPodUIDs = sets.List(failedUIDs)
	}

	return summary, summary.failed > 0
}

func (s podFailureSummary) message(duringResume bool) string {
	scope := "observed pods failed"
	if duringResume {
		scope = "observed pods failed during resume"
	}
	message := fmt.Sprintf("%d/%d %s; primary reason=%s; sample pod=%s", s.failed, s.observed, scope, s.primaryReason, s.samplePod)
	if s.sampleDetail != "" {
		message += "; sample detail=" + s.sampleDetail
	}
	return message
}

func buildRuntimeView(batchSbx *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod) runtimeView {
	newStatus := batchSbx.Status.DeepCopy()
	newStatus.ObservedGeneration = batchSbx.Generation
	newStatus.Replicas = 0
	newStatus.Allocated = 0
	newStatus.Ready = 0

	ipList := make([]string, len(pods))
	for i, pod := range pods {
		newStatus.Replicas++
		if utils.IsAssigned(pod) {
			newStatus.Allocated++
			// On rapid scale-out the old pod can still occupy its index.
			// Leave its endpoint empty until the replacement gets an IP.
			if pod.DeletionTimestamp == nil || !supportsDedicatedScaleDown(batchSbx) {
				ipList[i] = pod.Status.PodIP
			}
		}
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning && utils.IsPodReady(pod) {
			newStatus.Ready++
		}
	}

	switch batchSbx.Status.Phase {
	case sandboxv1alpha1.BatchSandboxPhasePausing, sandboxv1alpha1.BatchSandboxPhasePaused:
		// Keep lifecycle-owned stable phases unchanged.
	case sandboxv1alpha1.BatchSandboxPhaseResuming:
		applyResumingRuntimePhase(newStatus, pods)
	default:
		applySteadyRuntimePhase(batchSbx, newStatus, pods)
	}

	pending := newStatus.Phase == sandboxv1alpha1.BatchSandboxPhasePending
	var previousProgressing *sandboxv1alpha1.BatchSandboxCondition
	if pending {
		for _, c := range newStatus.Conditions {
			if c.Type == sandboxv1alpha1.BatchSandboxConditionProgressing {
				previousProgressing = c.DeepCopy()
			}
		}
	}
	applyBatchSandboxPhaseConditions(newStatus)
	if pending {
		applyImagePullProgress(newStatus, previousProgressing, pods)
	}

	return runtimeView{
		status:          newStatus,
		endpointIPs:     ipList,
		resumeCompleted: batchSbx.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseResuming && newStatus.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed,
	}
}

// isResumeInFlight reports whether a resume request has been issued but not yet
// acknowledged, mirroring the dispatch table's resume detection. It is used to
// preserve resume failure semantics when the cached phase lags behind.
func isResumeInFlight(batchSbx *sandboxv1alpha1.BatchSandbox) bool {
	return batchSbx.Generation > batchSbx.Status.PauseObservedGeneration &&
		batchSbx.Spec.Pause != nil && !*batchSbx.Spec.Pause
}

func applyResumingRuntimePhase(status *sandboxv1alpha1.BatchSandboxStatus, pods []*corev1.Pod) {
	if summary, hasFailures := summarizePodFailures(pods); hasFailures {
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, summary.primaryReason, summary.message(true))
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, summary.primaryReason, summary.message(false))
		status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
		// Resume failures are terminal: clear provenance so they cannot later be
		// reinterpreted as a recoverable steady-state Pod failure.
		status.FailedPodUIDs = nil
		return
	}
	if status.Ready > 0 {
		status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
		status.FailedPodUIDs = nil
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
		return
	}
	// A restored workload whose main container already exited cleanly (before the
	// pod ever became Ready again) is finished: converge to the sticky Completed
	// phase instead of staying in Resuming until expireTime.
	if message, completed := summarizePodCompletions(pods); completed {
		status.Phase = sandboxv1alpha1.BatchSandboxPhaseCompleted
		status.FailedPodUIDs = nil
		recordCompletedReadyCondition(status, message)
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionFalse, "", "")
	}
}

func applySteadyRuntimePhase(batchSbx *sandboxv1alpha1.BatchSandbox, status *sandboxv1alpha1.BatchSandboxStatus, pods []*corev1.Pod) {
	summary, hasFailures := summarizePodFailures(pods)
	if batchSbx.Status.Phase == "" || batchSbx.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePending {
		summary, hasFailures = summarizeTerminalPodFailures(excludeAdmissionRecovery(pods))
	}
	if hasFailures {
		if batchSbx.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseFailed {
			setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, summary.primaryReason, summary.message(false))
			// Under informer lag a resume-in-progress failure can be observed while the
			// cached phase is not Resuming; keep the resume failure semantics anyway.
			if isResumeInFlight(batchSbx) {
				setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, summary.primaryReason, summary.message(true))
				status.FailedPodUIDs = nil
			} else {
				status.FailedPodUIDs = summary.failedPodUIDs
			}
			status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
		} else if isResumeInFlight(batchSbx) {
			setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, summary.primaryReason, summary.message(true))
			status.FailedPodUIDs = nil
		} else if len(status.FailedPodUIDs) > 0 && !hasTrueBatchSandboxCondition(status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed) {
			// While already in a recoverable Failed state, record any additional
			// failing Pod UIDs so partial replacement cannot bypass UID checks.
			status.FailedPodUIDs = mergeFailedPodUIDs(status.FailedPodUIDs, summary)
		}
		return
	}

	if status.Phase == sandboxv1alpha1.BatchSandboxPhaseFailed {
		if !canRecoverFailedBatchSandbox(status, pods) {
			return
		}
		status.FailedPodUIDs = nil
	}

	// A completed sandbox is terminal: once the clean exit has been recorded, a
	// later Ready=0 reconcile (sidecar teardown, informer lag, pod removal) must
	// not regress the phase to Pending.
	if status.Phase == sandboxv1alpha1.BatchSandboxPhaseCompleted {
		status.FailedPodUIDs = nil
		return
	}

	// Completion detection runs after failure detection so a non-zero exit keeps
	// precedence and converges to Failed. A clean exit of the main container under
	// restartPolicy=Never is final: converge to the sticky Completed phase within
	// one reconcile instead of regressing to Pending until expireTime.
	if message, completed := summarizePodCompletions(pods); completed {
		status.Phase = sandboxv1alpha1.BatchSandboxPhaseCompleted
		status.FailedPodUIDs = nil
		recordCompletedReadyCondition(status, message)
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
		return
	}

	status.FailedPodUIDs = nil
	setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
	if status.Ready > 0 {
		status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
		return
	}
	status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
}

// Persist the UID change before deleting any Pods. After a conflict or restart,
// a missing Pod no longer tells us whether its index was deliberately removed.
func (r *BatchSandboxReconciler) retireScaledDownFailures(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, retained, excess []*corev1.Pod) error {
	if len(excess) == 0 || bs.Status.Phase != sandboxv1alpha1.BatchSandboxPhaseFailed || len(bs.Status.FailedPodUIDs) == 0 ||
		isResumeInFlight(bs) || hasTrueBatchSandboxCondition(bs.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed) {
		return nil
	}

	removed := sets.New[string]()
	for _, pod := range excess {
		if pod.UID != "" && metav1.IsControlledBy(pod, bs) {
			removed.Insert(string(pod.UID))
		}
	}
	before := bs.DeepCopy()
	bs.Status.FailedPodUIDs = slices.DeleteFunc(bs.Status.FailedPodUIDs, removed.Has)
	if len(bs.Status.FailedPodUIDs) == len(before.Status.FailedPodUIDs) {
		return nil
	}

	// Failed without recorded UIDs is terminal. Preserve any newly observed
	// failures on retained Pods, otherwise let the normal readiness check run.
	if len(bs.Status.FailedPodUIDs) == 0 {
		if summary, failed := summarizePodFailures(retained); failed {
			bs.Status.FailedPodUIDs = summary.failedPodUIDs
			setConditionInStatus(&bs.Status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, summary.primaryReason, summary.message(false))
		} else {
			bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
			setConditionInStatus(&bs.Status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
			applyBatchSandboxPhaseConditions(&bs.Status)
		}
	}
	return r.Status().Patch(ctx, bs, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func mergeFailedPodUIDs(existing []string, summary podFailureSummary) []string {
	if summary.hasUnidentifiedFailure {
		return nil
	}
	merged := sets.New[string]()
	for _, uid := range existing {
		if uid == "" {
			return nil
		}
		merged.Insert(uid)
	}
	merged.Insert(summary.failedPodUIDs...)
	if merged.Len() == 0 {
		return nil
	}
	return sets.List(merged)
}

// canRecoverFailedBatchSandbox reports whether every failed Pod UID recorded on
// the BatchSandbox is observed Running and Ready with its main container Running.
// Resume failures and legacy failures without provenance remain terminal.
func canRecoverFailedBatchSandbox(status *sandboxv1alpha1.BatchSandboxStatus, pods []*corev1.Pod) bool {
	if len(status.FailedPodUIDs) == 0 || status.Ready <= 0 {
		return false
	}
	if hasTrueBatchSandboxCondition(status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed) {
		return false
	}
	recoveredUIDs := sets.New[string]()
	for _, pod := range pods {
		if isRecoveredPod(pod) {
			recoveredUIDs.Insert(string(pod.UID))
		}
	}
	for _, uid := range status.FailedPodUIDs {
		if uid == "" || !recoveredUIDs.Has(uid) {
			return false
		}
	}
	return true
}

func isRecoveredPod(pod *corev1.Pod) bool {
	if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil {
		return false
	}
	if pod.Status.Phase != corev1.PodRunning || !utils.IsPodReady(pod) {
		return false
	}
	return isMainContainerRunning(pod)
}

func isMainContainerRunning(pod *corev1.Pod) bool {
	if len(pod.Spec.Containers) == 0 {
		return false
	}
	mainName := pod.Spec.Containers[0].Name
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != mainName {
			continue
		}
		return cs.State.Running != nil && cs.State.Waiting == nil && cs.State.Terminated == nil
	}
	return false
}

// excludeAdmissionRecovery drops pods recoverable by pod recovery, so stuck
// kubelet admission rejections do not freeze a never-Ready sandbox.
func excludeAdmissionRecovery(pods []*corev1.Pod) []*corev1.Pod {
	filtered := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if isRecoverableAdmissionFailure(pod) {
			continue
		}
		filtered = append(filtered, pod)
	}
	return filtered
}

func hasTerminalPodFailureCondition(conditions []sandboxv1alpha1.BatchSandboxCondition) bool {
	for _, condition := range conditions {
		if condition.Type != sandboxv1alpha1.BatchSandboxConditionPodFailed || condition.Status != sandboxv1alpha1.ConditionTrue {
			continue
		}
		switch condition.Reason {
		case terminalPodFailedReason, terminalPodDisruptedReason, terminalContainerFailedReason, terminalInitContainerFailedReason:
			return true
		}
	}
	return false
}

// isInitialUnallocatedSandbox returns true when the sandbox has just been created
// and no pods have been allocated yet. In this case we skip writing the initial
// Pending status — the next reconcile after allocation will write Succeed directly.
func isInitialUnallocatedSandbox(batchSbx *sandboxv1alpha1.BatchSandbox, view runtimeView) bool {
	return view.status.Replicas == 0 && batchSbx.Status.Phase == "" &&
		batchSbx.Spec.Replicas != nil && *batchSbx.Spec.Replicas > 0 &&
		!hasTrueBatchSandboxCondition(
			view.status.Conditions,
			sandboxv1alpha1.BatchSandboxConditionPoolAllocationPending,
		)
}

func hasTrueBatchSandboxCondition(
	conditions []sandboxv1alpha1.BatchSandboxCondition,
	conditionType sandboxv1alpha1.BatchSandboxConditionType,
) bool {
	for _, condition := range conditions {
		if condition.Type == conditionType && condition.Status == sandboxv1alpha1.ConditionTrue {
			return true
		}
	}
	return false
}

func (r *BatchSandboxReconciler) persistRuntimeView(
	ctx context.Context,
	batchSbx *sandboxv1alpha1.BatchSandbox,
	view runtimeView,
) (time.Duration, []error) {
	// Task cleanup runs before persistence and must continue during deletion.
	// Its runtime view no longer describes a live sandbox, so do not publish it.
	if batchSbx.DeletionTimestamp != nil {
		return 0, nil
	}

	var aggErrors []error
	log := logf.FromContext(ctx)
	if !equality.Semantic.DeepEqual(*view.status, batchSbx.Status) {
		if isInitialUnallocatedSandbox(batchSbx, view) {
			return 0, aggErrors
		}
		// Skip redundant status writes caused by informer cache lag: if we recently
		// patched status but the informer hasn't seen the new RV yet, the diff is a
		// false positive. Allow a 10s safety valve in case the cache never catches up.
		if satisfied, dur := r.StatusRVExpectation.IsSatisfied(batchSbx); !satisfied {
			if dur < 10*time.Second {
				log.Info("Skipping status update: informer cache is stale", "unsatisfiedDuration", dur.String())
				return time.Second, aggErrors
			}
			log.Info("Proceeding with status update despite stale cache (timeout exceeded)", "unsatisfiedDuration", dur.String())
		}
		if err := r.updateStatus(ctx, batchSbx, view.status); err != nil {
			aggErrors = append(aggErrors, err)
			return 0, aggErrors
		}
	}

	// Updating endpoints advances resourceVersion; persist status first so its
	// optimistic lock still matches the object used to compute the runtime view.
	if err := r.patchBatchSandboxEndpoints(ctx, batchSbx, view.endpointIPs); err != nil {
		aggErrors = append(aggErrors, err)
	}

	if view.status.Phase == sandboxv1alpha1.BatchSandboxPhaseSucceed ||
		view.status.Phase == sandboxv1alpha1.BatchSandboxPhaseCompleted {
		// Completed implies the resume succeeded and the workload then finished;
		// the internal pause snapshot is obsolete either way.
		if err := r.deleteInternalPauseSnapshot(ctx, batchSbx); err != nil {
			log.Error(err, "Failed to delete SandboxSnapshot after successful resume")
			aggErrors = append(aggErrors, err)
		}
	}
	return 0, aggErrors
}

func (r *BatchSandboxReconciler) patchBatchSandboxEndpoints(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox, endpointIPs []string) error {
	// Pending Pods reserve empty slots. Avoid advancing resourceVersion until
	// the first IP arrives, but always allow clearing published addresses.
	current, exists := batchSbx.Annotations[annotationSandboxEndpoints]
	if !exists && !slices.ContainsFunc(endpointIPs, func(ip string) bool { return ip != "" }) {
		return nil
	}
	raw, _ := json.Marshal(endpointIPs)
	if current == string(raw) {
		return nil
	}
	log := logf.FromContext(ctx)
	patchData, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{
				annotationSandboxEndpoints: string(raw),
			},
		},
	})
	log.Info("Patching BatchSandbox endpoints", "resourceVersion", batchSbx.ResourceVersion, "patchData", string(patchData))
	obj := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Namespace: batchSbx.Namespace, Name: batchSbx.Name}}
	return r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patchData))
}

func (r *BatchSandboxReconciler) updateStatus(ctx context.Context, batchSandbox *sandboxv1alpha1.BatchSandbox, newStatus *sandboxv1alpha1.BatchSandboxStatus) error {
	log := logf.FromContext(ctx)
	mergedStatus := newStatus.DeepCopy()
	mergedStatus.Conditions = mergeLifecycleConditions(mergedStatus.Conditions, batchSandbox.Status.Conditions)
	patchData, err := marshalStatusMergePatch(batchSandbox, mergedStatus)
	if err != nil {
		return fmt.Errorf("failed to marshal status patch: %w", err)
	}
	log.Info("Patching BatchSandbox status", "resourceVersion", batchSandbox.ResourceVersion, "phase", mergedStatus.Phase, "patchData", string(patchData))
	obj := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Namespace: batchSandbox.Namespace, Name: batchSandbox.Name}}
	if err := r.Status().Patch(ctx, obj, client.RawPatch(types.MergePatchType, patchData)); err != nil {
		return err
	}
	r.StatusRVExpectation.Expect(obj)
	return nil
}

// marshalStatusMergePatch encodes a JSON merge patch for BatchSandbox status.
// Because FailedPodUIDs carries omitempty, clearing persisted UIDs requires an
// explicit JSON null so the apiserver deletes the key instead of keeping it.
func marshalStatusMergePatch(
	batchSandbox *sandboxv1alpha1.BatchSandbox,
	mergedStatus *sandboxv1alpha1.BatchSandboxStatus,
) ([]byte, error) {
	if len(batchSandbox.Status.FailedPodUIDs) == 0 || len(mergedStatus.FailedPodUIDs) > 0 {
		return json.Marshal(map[string]any{
			"metadata": map[string]string{"resourceVersion": batchSandbox.ResourceVersion},
			"status":   mergedStatus,
		})
	}
	rawStatus, err := json.Marshal(mergedStatus)
	if err != nil {
		return nil, err
	}
	statusPatch := make(map[string]any)
	decoder := json.NewDecoder(bytes.NewReader(rawStatus))
	decoder.UseNumber()
	if err := decoder.Decode(&statusPatch); err != nil {
		return nil, err
	}
	statusPatch["failedPodUIDs"] = nil
	return json.Marshal(map[string]any{
		"metadata": map[string]string{"resourceVersion": batchSandbox.ResourceVersion},
		"status":   statusPatch,
	})
}

func mergeLifecycleConditions(
	desired []sandboxv1alpha1.BatchSandboxCondition,
	latest []sandboxv1alpha1.BatchSandboxCondition,
) []sandboxv1alpha1.BatchSandboxCondition {
	merged := append([]sandboxv1alpha1.BatchSandboxCondition(nil), desired...)
	hasCondition := make(map[sandboxv1alpha1.BatchSandboxConditionType]struct{}, len(desired))
	for _, cond := range desired {
		hasCondition[cond.Type] = struct{}{}
	}
	for _, cond := range latest {
		if !isLifecycleOwnedCondition(cond.Type) {
			continue
		}
		if _, exists := hasCondition[cond.Type]; exists {
			continue
		}
		merged = append(merged, cond)
	}
	return merged
}

func isLifecycleOwnedCondition(conditionType sandboxv1alpha1.BatchSandboxConditionType) bool {
	switch conditionType {
	case sandboxv1alpha1.BatchSandboxConditionPauseFailed,
		sandboxv1alpha1.BatchSandboxConditionResumeFailed:
		return true
	default:
		return false
	}
}
