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
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/strategy"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

const resumeSnapshotUIDAnnotation = "sandbox.opensandbox.io/resume-snapshot-uid"

func isPodReplacementNever(bs *sandboxv1alpha1.BatchSandbox) bool {
	return bs.Spec.PoolRef == "" && bs.Spec.PodReplacementPolicy == sandboxv1alpha1.BatchSandboxPodReplacementPolicyNever
}

func canResumeUnderNever(bs *sandboxv1alpha1.BatchSandbox) bool {
	if bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhasePaused {
		return true
	}
	return bs.Status.Phase == sandboxv1alpha1.BatchSandboxPhaseFailed &&
		hasTrueBatchSandboxCondition(bs.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed) &&
		!hasTerminalPodFailureCondition(bs.Status.Conditions)
}

func desiredDedicatedReplicas(bs *sandboxv1alpha1.BatchSandbox) int32 {
	return ptr.Deref(bs.Spec.Replicas, 1)
}

func templateResumeSnapshotUID(template *corev1.PodTemplateSpec) string {
	if template == nil {
		return ""
	}
	return template.Annotations[resumeSnapshotUIDAnnotation]
}

func isPodFromCurrentResume(pod *corev1.Pod, bs *sandboxv1alpha1.BatchSandbox) bool {
	expected := templateResumeSnapshotUID(bs.Spec.Template)
	return expected == "" || pod.Annotations[resumeSnapshotUIDAnnotation] == expected
}

func podsForCurrentResume(bs *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod) []*corev1.Pod {
	var restored []*corev1.Pod
	for _, pod := range pods {
		if isPodFromCurrentResume(pod, bs) {
			restored = append(restored, pod)
		}
	}
	return restored
}

func matchesRecordedStartedPod(bs *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod) bool {
	idx, err := parseIndex(pod)
	if err != nil || idx < 0 || idx >= int(desiredDedicatedReplicas(bs)) || pod.DeletionTimestamp != nil {
		return false
	}
	for _, entry := range bs.Status.StartedPods {
		if int(entry.Index) == idx && entry.UID == pod.UID {
			return true
		}
	}
	return false
}

func hasDedicatedPodStarted(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Status.Phase == corev1.PodSucceeded || utils.IsPodReady(pod) {
		return true
	}
	if len(pod.Spec.Containers) == 0 {
		return false
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == pod.Spec.Containers[0].Name {
			return ptr.Deref(cs.Started, false) || cs.State.Running != nil || cs.State.Terminated != nil ||
				cs.LastTerminationState.Terminated != nil || cs.RestartCount > 0
		}
	}
	return false
}

type podReplacementObservation struct {
	enforced       bool
	startedPods    []sandboxv1alpha1.BatchSandboxStartedPod
	startedByIndex map[int32]types.UID
	lostIndices    []int32
}

func (obs podReplacementObservation) protects(pod *corev1.Pod, podIndex map[string]int) bool {
	if !obs.enforced {
		return false
	}
	if idx, ok := podIndex[pod.Name]; ok && idx >= 0 && obs.startedByIndex[int32(idx)] != "" {
		return true
	}
	return hasDedicatedPodStarted(pod)
}

func observePodReplacement(bs *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod, podIndex map[string]int) podReplacementObservation {
	obs := podReplacementObservation{enforced: isPodReplacementNever(bs)}
	phase := bs.Status.Phase
	if !obs.enforced || phase == sandboxv1alpha1.BatchSandboxPhasePaused {
		return obs
	}
	desired := desiredDedicatedReplicas(bs)
	obs.startedByIndex = make(map[int32]types.UID, len(bs.Status.StartedPods))
	for _, entry := range bs.Status.StartedPods {
		if entry.Index >= 0 && entry.Index < desired && entry.UID != "" {
			obs.startedByIndex[entry.Index] = entry.UID
		}
	}
	for _, pod := range pods {
		idx, ok := podIndex[pod.Name]
		if !ok || idx < 0 || idx >= int(desired) || pod.UID == "" {
			continue
		}
		if obs.startedByIndex[int32(idx)] != "" {
			continue
		}
		if phase == sandboxv1alpha1.BatchSandboxPhasePausing && pod.DeletionTimestamp != nil ||
			phase == sandboxv1alpha1.BatchSandboxPhaseResuming && !isPodFromCurrentResume(pod, bs) {
			continue
		}
		if hasDedicatedPodStarted(pod) {
			obs.startedByIndex[int32(idx)] = pod.UID
		}
	}
	if len(obs.startedByIndex) == 0 {
		return obs
	}
	obs.startedPods = make([]sandboxv1alpha1.BatchSandboxStartedPod, 0, len(obs.startedByIndex))
	for idx, uid := range obs.startedByIndex {
		obs.startedPods = append(obs.startedPods, sandboxv1alpha1.BatchSandboxStartedPod{Index: idx, UID: uid})
	}
	slices.SortFunc(obs.startedPods, func(a, b sandboxv1alpha1.BatchSandboxStartedPod) int { return int(a.Index - b.Index) })
	if bs.DeletionTimestamp == nil && phase != sandboxv1alpha1.BatchSandboxPhasePausing && phase != sandboxv1alpha1.BatchSandboxPhaseCompleted {
		obs.lostIndices = computeLostStartedIndices(obs.startedPods, pods, podIndex)
	}
	return obs
}

// A live read can disprove a loss and fold newly started siblings, but must
// never erase execution already observed in the cache.
func recheckPodReplacementLiveness(bs *sandboxv1alpha1.BatchSandbox, obs podReplacementObservation, pods []*corev1.Pod, podIndex map[string]int) podReplacementObservation {
	merged := *bs
	merged.Status.StartedPods = obs.startedPods
	return observePodReplacement(&merged, pods, podIndex)
}

func computeLostStartedIndices(started []sandboxv1alpha1.BatchSandboxStartedPod, pods []*corev1.Pod, podIndex map[string]int) []int32 {
	live := make(map[int]types.UID, len(pods))
	for _, pod := range pods {
		if idx, ok := podIndex[pod.Name]; ok && pod.DeletionTimestamp == nil {
			live[idx] = pod.UID
		}
	}
	var lost []int32
	for _, entry := range started {
		if live[int(entry.Index)] != entry.UID {
			lost = append(lost, entry.Index)
		}
	}
	return lost
}

func markPodLost(status *sandboxv1alpha1.BatchSandboxStatus, lost []int32, resuming bool) {
	status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
	status.Ready = 0
	status.FailedPodUIDs = nil
	if hasTerminalPodFailureCondition(status.Conditions) {
		return
	}
	message := fmt.Sprintf("Started Pod lost for replica indices %v; podReplacementPolicy is Never", lost)
	setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, terminalPodLostReason, message)
	if resuming {
		setConditionInStatus(status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, terminalPodLostReason, message)
	}
}

func (r *BatchSandboxReconciler) listLiveDedicatedPods(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) ([]*corev1.Pod, error) {
	if r.APIReader == nil {
		return r.listPods(ctx, strategy.NewPoolStrategy(bs), bs)
	}
	// The cache's owner index is unavailable on live reads. Narrow by label, then verify the UID.
	list := &corev1.PodList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(bs.Namespace), client.MatchingLabels{labelBatchSandboxNameKey: bs.Name}); err != nil {
		return nil, err
	}
	var pods []*corev1.Pod
	for i := range list.Items {
		if slices.Contains(fieldindex.OwnerIndexFunc(&list.Items[i]), string(bs.UID)) {
			pods = append(pods, &list.Items[i])
		}
	}
	return pods, nil
}
