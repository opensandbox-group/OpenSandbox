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
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strconv"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const warmMappingTimeout = 15 * time.Minute
const warmMappingPollInterval = 30 * time.Second

// WarmMappingReconciler maintains control-plane liveness. Only the node agent
// may claim an operation, report Ready, or acknowledge runtime cleanup.
type WarmMappingReconciler struct {
	client.Client
	APIReader client.Reader
	Now       func() time.Time
}

// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=warmmappings,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=warmmappings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=warmmappings/finalizers,verbs=update
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=sandboxsnapshots,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;delete;patch

func (r *WarmMappingReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *WarmMappingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	m := &sandboxv1alpha1.WarmMapping{}
	if err := r.reader().Get(ctx, req.NamespacedName, m); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	claimed := warmHasOperationEvidence(m)
	if !m.DeletionTimestamp.IsZero() {
		if claimed {
			return r.failWarm(ctx, m, "WARM_DELETING", "Waiting for node-owned preparation assets to be removed.", true)
		}
		if controllerutil.RemoveFinalizer(m, snapshotuse.WarmConsumerFinalizer) {
			// Update is an RV CAS, including against a simultaneous status claim.
			return ctrl.Result{}, r.Client.Update(ctx, m)
		}
		return ctrl.Result{}, nil
	}
	if controllerutil.AddFinalizer(m, snapshotuse.WarmConsumerFinalizer) {
		return ctrl.Result{RequeueAfter: time.Millisecond}, r.Client.Update(ctx, m)
	}
	if m.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed {
		if !claimed && m.Status.ObservedGeneration != m.Generation {
			// A changed, never-claimed request has no prior node operation to
			// collect. Preserve the original creation-bounded retry budget.
			m.Status = sandboxv1alpha1.WarmMappingStatus{Phase: sandboxv1alpha1.WarmMappingPhasePending}
			return ctrl.Result{RequeueAfter: time.Millisecond}, r.Client.Status().Update(ctx, m)
		}
		// The agent owns failed-operation cleanup progress. Do not re-open
		// settled cleanup or overwrite its evidence on every watch event.
		return ctrl.Result{RequeueAfter: warmMappingPollInterval}, nil
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	if m.Status.Phase != sandboxv1alpha1.WarmMappingPhaseReady &&
		(m.CreationTimestamp.IsZero() || now.Before(m.CreationTimestamp.Time) || !now.Before(m.CreationTimestamp.Add(warmMappingTimeout))) {
		return r.failWarm(ctx, m, "WARM_TIMEOUT", "Snapshot preparation exceeded its absolute deadline.", claimed)
	}
	// Retain the old node when a mutable spec requests a different target.
	nodeName := m.Status.NodeName
	if nodeName == "" {
		nodeName = m.Spec.NodeName
	}
	node := &corev1.Node{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return r.failWarm(ctx, m, "WARM_NODE_UNAVAILABLE", "The preparation node is unavailable; retained assets require node verification.", claimed)
		}
		return ctrl.Result{}, err
	}
	ready := false
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			ready = condition.Status == corev1.ConditionTrue
		}
	}
	if !node.DeletionTimestamp.IsZero() || !ready {
		return r.failWarm(ctx, m, "WARM_NODE_UNAVAILABLE", "The preparation node is unavailable; retained assets require node verification.", claimed)
	}
	if claimed && (m.Status.Binding == nil || m.Status.OperationGeneration != m.Generation || m.Status.NodeName != m.Spec.NodeName || m.Status.Binding.SnapshotName != m.Spec.SnapshotName) {
		return r.failWarm(ctx, m, "WARM_SPEC_CHANGED", "The previous preparation operation must be cleaned before a new request is claimed.", true)
	}
	source := &sandboxv1alpha1.SandboxSnapshot{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: m.Spec.SnapshotName}, source); err != nil {
		if apierrors.IsNotFound(err) {
			return r.failWarm(ctx, m, "WARM_SOURCE_UNAVAILABLE", "The source snapshot is unavailable.", claimed)
		}
		return ctrl.Result{}, err
	}
	// The recorded source node is publication provenance. Warm may execute on
	// any Ready node; the node agent independently proves artifact ownership and
	// runtime compatibility before importing anything.
	valid := snapshotuse.ValidateWarmRequestSource(m, source) == nil && source.UID != "" && source.DeletionTimestamp.IsZero() && isVMSnapshotPolicy(source) &&
		source.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseSucceed && source.Status.ObservedGeneration == source.Generation
	if b := m.Status.Binding; b != nil {
		valid = valid && snapshotuse.ValidateWarmSnapshotBinding(b) == nil && string(source.UID) == b.SnapshotUID && source.Generation == b.SnapshotGeneration &&
			source.Spec.RuntimeClassName == b.RuntimeClassName && source.Status.RestoreManifestDigest == b.ManifestDigest && source.Status.ArchiveSha256 == b.ArtifactDigest && source.Status.ArtifactSizeBytes == b.ArtifactSizeBytes
	}
	if !valid {
		return r.failWarm(ctx, m, "WARM_SOURCE_UNAVAILABLE", "The source snapshot no longer matches this warm request.", claimed)
	}
	if m.Status.Phase == sandboxv1alpha1.WarmMappingPhaseReady {
		// Warm has sealed and verified the node-local artifacts. Prebuild the
		// gated restore Pod now so restore does not pay object creation and
		// controller latency on its critical path. Failure here is reported but
		// never invalidates the warm artifacts themselves.
		if err := r.ensurePrebuiltRestorePod(ctx, m, source); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to prebuild restore Pod", "warmMapping", m.Name, "snapshot", source.Name)
		}
	}
	// Leave pristine status empty/Pending so the node can claim it atomically.
	return ctrl.Result{RequeueAfter: warmMappingPollInterval}, nil
}

// prebuiltRestorePodName is deterministic per snapshot so repeated warm
// requests and controller retries converge on one gated Pod.
func prebuiltRestorePodName(snapshotUID string) string {
	sum := sha256.Sum256([]byte(snapshotUID))
	return "osb-restore-" + hex.EncodeToString(sum[:])[:32]
}

// ensurePrebuiltRestorePod creates the gated restore Pod owned by the
// SandboxSnapshot. The Pod is never scheduled while the restore scheduling
// gate is present, so no microVM is loaded at warm time.
func (r *WarmMappingReconciler) ensurePrebuiltRestorePod(ctx context.Context, m *sandboxv1alpha1.WarmMapping, source *sandboxv1alpha1.SandboxSnapshot) error {
	if source == nil || source.UID == "" || source.Status.RestoreWorkloadTemplate == nil {
		return nil
	}
	template, err := BuildPrebuiltRestorePodTemplate(source.Status.RestoreWorkloadTemplate, source)
	if err != nil {
		// Old or incomplete snapshots simply do not get the fast path.
		return nil
	}
	key := client.ObjectKey{Namespace: source.Namespace, Name: prebuiltRestorePodName(string(source.UID))}
	existing := &corev1.Pod{}
	switch err := r.reader().Get(ctx, key, existing); {
	case err == nil:
		if !prebuiltRestorePodOwnedBySnapshot(existing, source) {
			return nil
		}
		if prebuiltRestorePodSpecMatches(existing, template) {
			return nil
		}
		if existing.DeletionTimestamp.IsZero() {
			return r.Client.Delete(ctx, existing, client.Preconditions{UID: &existing.UID, ResourceVersion: &existing.ResourceVersion})
		}
		return nil
	case !apierrors.IsNotFound(err):
		return err
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: key.Namespace,
			Labels: map[string]string{
				LabelPrebuiltRestorePod:         "true",
				LabelPrebuiltRestoreSnapshotUID: string(source.UID),
			},
			Annotations: map[string]string{
				// Consumer identity is stamped only at adoption. Marking the
				// prebuilt Pod as a restore consumer now would block snapshot
				// deletion until the owner-reference GC ran, which cannot
				// happen while deletion is blocked.
				AnnotationPrebuiltRestorePod:        "true",
				AnnotationRestoreSnapshotGeneration: strconv.FormatInt(source.Generation, 10),
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(source, sandboxv1alpha1.GroupVersion.WithKind("SandboxSnapshot"))},
		},
		Spec: template.Spec,
	}
	for label, value := range template.Labels {
		if _, reserved := pod.Labels[label]; !reserved {
			pod.Labels[label] = value
		}
	}
	for annotation, value := range template.Annotations {
		if _, reserved := pod.Annotations[annotation]; !reserved {
			pod.Annotations[annotation] = value
		}
	}
	if !hasRestoreSchedulingGate(pod) {
		pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: restoreSchedulingGate})
	}
	if err := r.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func prebuiltRestorePodOwnedBySnapshot(pod *corev1.Pod, snapshot *sandboxv1alpha1.SandboxSnapshot) bool {
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.UID == snapshot.UID && owner.Name == snapshot.Name && owner.Kind == "SandboxSnapshot" && owner.APIVersion == sandboxv1alpha1.GroupVersion.String()
}

func (r *WarmMappingReconciler) failWarm(ctx context.Context, m *sandboxv1alpha1.WarmMapping, code, message string, pending bool) (ctrl.Result, error) {
	previous := m.Status.DeepCopy()
	m.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
	m.Status.ObservedGeneration = m.Generation
	m.Status.ErrorCode, m.Status.ErrorMessage, m.Status.CleanupPending = code, message, pending
	if !reflect.DeepEqual(*previous, m.Status) {
		if err := r.Client.Status().Update(ctx, m); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: warmMappingPollInterval}, nil
}

// Controller-written failure messages are not evidence of node mutations. Any
// node binding, timestamp, Ready state or residual resource is conservative.
func warmHasOperationEvidence(m *sandboxv1alpha1.WarmMapping) bool {
	s := m.Status
	return s.Binding != nil || s.OperationID != "" || s.OperationGeneration != 0 || s.AgentPodUID != "" || s.NodeName != "" ||
		s.StartTime != nil || s.Deadline != nil || s.CompletionTime != nil || s.ImageRef != "" || s.LeaseID != "" || s.SizeBytes != 0 || s.CleanupPending || s.Phase == sandboxv1alpha1.WarmMappingPhaseReady
}
