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

package checkpointagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

const (
	ClaimAgentAnnotation       = "sandbox.opensandbox.io/checkpoint-agent"
	ClaimOperationAnnotation   = "sandbox.opensandbox.io/checkpoint-operation"
	ClaimDeadlineAnnotation    = "sandbox.opensandbox.io/checkpoint-deadline"
	ClaimSourcePodAnnotation   = "sandbox.opensandbox.io/checkpoint-source-pod"
	ClaimSourceUIDAnnotation   = "sandbox.opensandbox.io/checkpoint-source-uid"
	ClaimSourceTaskAnnotation  = "sandbox.opensandbox.io/checkpoint-source-task"
	ClaimNodeAnnotation        = "sandbox.opensandbox.io/checkpoint-node"
	ErrorCheckpointFailed      = "CHECKPOINT_FAILED"
	ErrorCapabilityUnsupported = "CAPABILITY_NOT_SUPPORTED"
	ErrorSourceNotFound        = "SNAPSHOT_SOURCE_NOT_FOUND"
	ErrorRuntimeIncompatible   = "RUNTIME_INCOMPATIBLE"
	ErrorArtifactUploadFailed  = "ARTIFACT_UPLOAD_FAILED"
)

// ShimAPI is the narrow runtime operation used by Agent. Keeping it small
// allows the Kubernetes reconciliation path to be tested without a live shim.
type ShimAPI interface {
	Checkpoint(context.Context, ShimCheckpointRequest) error
	Close() error
}

type ShimDialer func(context.Context, string) (ShimAPI, error)

// RuntimeFingerprintProvider collects the node-owned runtime identity used by
// restore compatibility checks. It intentionally receives only the source Pod
// and returns the public contract type, so runtime-specific metadata cannot be
// fabricated by the API server.
type RuntimeFingerprintProvider func(context.Context, *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error)

// RestoreArtifactPublisher publishes the immutable Kata trusted restore
// manifest and its memory/state/config.dump objects. Implementations must
// derive all identity and BOM fields from measured node/runtime data and must
// fail closed when any required fact is unavailable.
type RestoreArtifactPublisher func(context.Context, string, *sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, *sandboxv1alpha1.RuntimeFingerprint) (manifestDigest, imageRef string, err error)

// RestoreManifestInputProvider supplies measured runtime/BOM/source/disk
// declarations for the immutable manifest. It is intentionally separate from
// the generic checkpoint flow so an adapter cannot silently invent them.
type RestoreManifestInputProvider func(context.Context, string, *sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, *sandboxv1alpha1.RuntimeFingerprint) (RestoreManifestInput, error)

// Agent is the node-local checkpoint worker. It only handles VM snapshots
// whose source Pod is running on NodeName; all metadata is fenced by CR UID,
// generation, and the agent claim annotation before status publication.
type Agent struct {
	Client                 client.Client
	APIReader              client.Reader
	NodeName               string
	AgentPodUID            string
	ContainerdSocket       string
	ContainerdStateDir     string
	ContainerdNamespace    string
	ScratchDir             string
	CleanupTerminalScratch bool
	terminalScratchProbe   func(context.Context, string, string) bool
	terminalScratchCRI     criapi.RuntimeServiceClient
	RestoreArtifactRoot    string
	// RestoreLogicalTemplate is the node-owned logical restore template
	// identifier. It is intentionally separate from the Kubernetes
	// RuntimeClass name (for example, firecracker-x86-v1 vs
	// kata-fc-restore-canary).
	RestoreLogicalTemplate string
	RestoreImageRefPrefix  string
	// OCIImporter imports the node-local OCI checkpoint layout into containerd
	// before the snapshot is marked usable for restore.
	OCIImporter           *ContainerdOCIImporter
	OCIImageRefPrefix     string
	ImageCleaner          *ContainerdImageCleaner
	cleanupSync           func(string) error
	Namespace             string
	RuntimeClassAllowList []string
	// ArtifactStore is the durable archive boundary. When nil, the agent
	// uses a node-local FileArtifactStore rooted at ScratchDir.
	ArtifactStore      ArtifactStore
	Timeout            time.Duration
	DialShim           ShimDialer
	ResolveTaskID      func(context.Context, *corev1.Pod) (string, error)
	RuntimeFingerprint RuntimeFingerprintProvider
	// Deprecated: callback publishers do not provide predeclared ownership.
	// They are rejected before checkpoint; use RestoreManifestInput instead.
	RestorePublisher     RestoreArtifactPublisher
	RestoreManifestInput RestoreManifestInputProvider
	// RestoreLeaseEvidence binds measured DM UUIDs to the exact containerd
	// snapshot leases before a trusted restore manifest is published.
	RestoreLeaseEvidence *RestoreLeaseEvidenceWriter
	// TrustedRestoreManifestInput authorizes the node-measurement provider to
	// publish the resolver manifest. The file evidence adapter must leave this
	// false because caller-supplied evidence is diagnostic only.
	TrustedRestoreManifestInput bool
	Now                         func() time.Time
}

func (a *Agent) SetupWithManager(mgr ctrl.Manager) error {
	if a.CleanupTerminalScratch {
		if err := mgr.Add(manager.RunnableFunc(a.runTerminalScratchSweep)); err != nil {
			return err
		}
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.SandboxSnapshot{}).
		Complete(a)
}

func (a *Agent) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.Client.Get(ctx, req.NamespacedName, snapshot); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := a.ProcessSnapshot(ctx, snapshot); err != nil {
		if errors.Is(err, errSnapshotCleanupPending) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// ProcessSnapshot performs one idempotent checkpoint attempt. A snapshot that
// belongs to another node or has a foreign active claim is deliberately left
// untouched so another agent can process it.
func (a *Agent) ProcessSnapshot(ctx context.Context, observed *sandboxv1alpha1.SandboxSnapshot) error {
	if observed != nil && !observed.DeletionTimestamp.IsZero() && observed.Spec.Policy.Type == sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot {
		return a.cleanupSnapshot(ctx, observed)
	}
	if observed == nil || observed.Spec.Policy.Type != sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot {
		return nil
	}
	if a.CleanupTerminalScratch && terminalScratchPhase(observed) {
		return a.cleanupTerminalScratch(ctx, observed)
	}
	if observed.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting {
		return nil
	}
	if !a.acceptsSnapshot(observed) {
		return nil
	}
	if a.Client == nil {
		return fmt.Errorf("checkpoint agent client is required")
	}
	now := a.clock()
	snapshot, claimed, err := a.claim(ctx, observed, now)
	if err != nil || !claimed {
		return err
	}
	operationCtx, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	pod, err := a.sourcePod(operationCtx, snapshot)
	if err != nil {
		if err == errSourceNotOnNode {
			return nil
		}
		return a.fail(ctx, snapshot, ErrorSourceNotFound, err)
	}
	if expected := strings.TrimSpace(snapshot.Spec.RuntimeClassName); expected != "" && pod.Spec.RuntimeClassName != nil && *pod.Spec.RuntimeClassName != expected {
		return a.fail(ctx, snapshot, ErrorRuntimeIncompatible, fmt.Errorf("source runtimeClassName %q does not match %q", *pod.Spec.RuntimeClassName, expected))
	}
	taskID, err := a.taskID(operationCtx, pod)
	if err != nil {
		return a.fail(ctx, snapshot, ErrorSourceNotFound, err)
	}
	workloadID, err := runningTaskID(pod)
	if err != nil {
		return a.fail(ctx, snapshot, ErrorSourceNotFound, err)
	}
	checkpointDir := filepath.Join(a.scratchDir(), string(snapshot.UID), "checkpoint")
	socket, err := ShimSocketPath(a.containerdSocket(), a.containerdNamespace(), taskID, a.containerdStateDir())
	if err != nil {
		return a.fail(ctx, snapshot, ErrorCheckpointFailed, err)
	}
	fingerprint, err := a.runtimeFingerprint(operationCtx, pod, taskID)
	if err != nil {
		return a.fail(ctx, snapshot, ErrorRuntimeIncompatible, err)
	}
	if a.RestorePublisher != nil {
		return a.fail(ctx, snapshot, ErrorCapabilityUnsupported, fmt.Errorf("callback restore publishers cannot establish publication ownership; use the measured manifest provider"))
	}
	if a.RestoreArtifactRoot != "" && a.RestorePublisher == nil && a.RestoreManifestInput == nil {
		return a.fail(ctx, snapshot, ErrorCapabilityUnsupported, fmt.Errorf("restore artifact root configured without a manifest input provider"))
	}
	// A configured CRI resolver root opts the node into the trusted VM restore
	// path. Without a publisher that can derive and atomically stage the Kata
	// manifest and its memory/state objects, producing a plain checkpoint would
	// create metadata that cannot be restored. Fail before the irreversible
	// runtime checkpoint instead of reporting a misleading Succeed status.
	if strings.TrimSpace(a.RestoreArtifactRoot) != "" && a.RestorePublisher == nil && !a.TrustedRestoreManifestInput {
		return a.fail(ctx, snapshot, ErrorCapabilityUnsupported, fmt.Errorf("trusted restore artifact root is configured but no restore publisher is installed"))
	}
	// File hashing can outlive a Pod replacement or a workload restart. Read
	// the claimed source again before invoking the irreversible runtime RPC.
	currentPod, err := a.sourcePod(operationCtx, snapshot)
	if err != nil || currentPod.UID != pod.UID {
		return a.fail(ctx, snapshot, ErrorSourceNotFound, fmt.Errorf("claimed source Pod changed before checkpoint: %v", err))
	}
	currentTask, err := runningTaskID(currentPod)
	if err != nil || currentTask != workloadID {
		return a.fail(ctx, snapshot, ErrorSourceNotFound, fmt.Errorf("claimed source workload changed before checkpoint: %v", err))
	}
	latest := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.readClient().Get(operationCtx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Name}, latest); err != nil || !a.claimStillOwned(latest, snapshot) {
		return nil
	}
	store := a.ArtifactStore
	if store == nil {
		store = NewFileArtifactStore(a.scratchDir())
	}
	if strings.TrimSpace(a.RestoreArtifactRoot) != "" && a.RestorePublisher == nil && a.RestoreManifestInput != nil {
		if _, ok := store.(OCIArtifactPublisher); !ok || a.OCIImporter == nil {
			return a.fail(ctx, snapshot, ErrorCapabilityUnsupported, fmt.Errorf("trusted restore requires an OCI artifact store and containerd importer"))
		}
	}
	journal, publication, err := a.publicationIntent(snapshot, store)
	if err != nil {
		return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
	}
	for _, root := range []string{publication.Owner.ArtifactRoot, publication.Owner.ResolverRoot, publication.Owner.LeaseRoot} {
		if err := rejectPersistentRootInScratch(publication.Owner.ScratchRoot, root); err != nil {
			return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
		}
	}
	switch store.(type) {
	case *FileArtifactStore, *OCIFileArtifactStore:
		if err := requireUnusedPublicationPaths(publication); err != nil {
			return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
		}
	}
	if err := journal.Save(operationCtx, publication); err != nil {
		return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
	}
	store = publicationStore(store, publication.Owner)
	if a.CleanupTerminalScratch {
		err = createTerminalScratch(filepath.Join(publication.Owner.ScratchRoot, string(snapshot.UID), "checkpoint"), publication.Owner, snapshot, taskID)
	} else {
		err = os.MkdirAll(checkpointDir, 0o750)
	}
	if err != nil {
		return a.fail(ctx, snapshot, ErrorCheckpointFailed, err)
	}
	dial := a.DialShim
	if dial == nil {
		dial = func(ctx context.Context, socket string) (ShimAPI, error) { return DialTTRPCShim(ctx, socket) }
	}
	shim, err := dial(operationCtx, socket)
	if err != nil {
		return a.fail(ctx, snapshot, ErrorCheckpointFailed, err)
	}
	defer shim.Close()
	if err := shim.Checkpoint(operationCtx, ShimCheckpointRequest{ID: workloadID, Path: checkpointDir}); err != nil {
		code := classifyCheckpointError(err)
		var completed *checkpointCompletedResumeError
		if errors.As(err, &completed) {
			// Capture returned successfully, but source continuation did not.
			// No artifact or lease publication will run. Seal only the end of
			// this writer so the normal, deadline-fenced deletion can reap it.
			publication.PublisherFinished = true
			receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			sealErr := journal.Save(receiptCtx, publication)
			cancel()
			if sealErr != nil {
				err = errors.Join(err, fmt.Errorf("record end of checkpoint writer: %w", sealErr))
			}
		}
		return a.fail(ctx, snapshot, code, err)
	}
	if a.RestoreLeaseEvidence != nil {
		if err := a.RestoreLeaseEvidence.Prepare(operationCtx, checkpointDir, string(snapshot.UID)); err != nil {
			return a.fail(ctx, snapshot, ErrorCapabilityUnsupported, err)
		}
	}
	// Call only after the checkpoint RPC and lease preparation have completed,
	// and before invoking import or after import explicitly returns success.
	// The built-in file stores and resolver write synchronously; an uncertain
	// runtime RPC outcome must not authorize cleanup.
	failLocalPublication := func(code string, cause error) error {
		switch store.(type) {
		case *FileArtifactStore, *OCIFileArtifactStore:
			// Persist that the local writer returned even if the operation timed
			// out. This is cleanup evidence, not successful artifact publication.
			receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			publication.PublisherFinished = true
			if err := journal.Save(receiptCtx, publication); err != nil {
				cause = errors.Join(cause, fmt.Errorf("record end of local publication writer: %w", err))
			}
		}
		return a.fail(ctx, snapshot, code, cause)
	}
	if a.TrustedRestoreManifestInput && a.RestorePublisher == nil && a.RestoreArtifactRoot != "" {
		publication.Files, err = BuildCheckpointInventory(operationCtx, checkpointDir)
		if err != nil {
			return failLocalPublication(ErrorArtifactUploadFailed, err)
		}
		if err := journal.Save(operationCtx, publication); err != nil {
			return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
		}
	}
	artifact, err := store.Publish(operationCtx, string(snapshot.UID), checkpointDir)
	if err != nil {
		return failLocalPublication(ErrorArtifactUploadFailed, err)
	}
	if err := verifyCheckpointPublicationArtifact(operationCtx, artifact, publication.Files, false); err != nil {
		return failLocalPublication(ErrorArtifactUploadFailed, err)
	}
	if publication.Owner.ArtifactRoot != "" {
		archive := artifact
		publication.Archive = &archive
		if err := journal.Save(operationCtx, publication); err != nil {
			return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
		}
	}
	beginStage := checkpointPublishTimer(operationCtx, snapshot)
	var restoreManifestDigest, restoreImageRef string
	if publisher, ok := store.(OCIArtifactPublisher); ok {
		runtimeName := ""
		if fingerprint != nil {
			runtimeName = fingerprint.RuntimeType
			if runtimeName == "" {
				runtimeName = fingerprint.RuntimeHandler
			}
		}
		ociArtifact, publishErr := publisher.PublishOCI(operationCtx, string(snapshot.UID), publication.Owner.ImageRef, checkpointDir, runtimeName)
		if publishErr != nil {
			return failLocalPublication(ErrorArtifactUploadFailed, publishErr)
		}
		if err := verifyCheckpointPublicationArtifact(operationCtx, ociArtifact, publication.Files, true); err != nil {
			return failLocalPublication(ErrorArtifactUploadFailed, err)
		}
		publication.OCI = &ociArtifact
		if err := journal.Save(operationCtx, publication); err != nil {
			return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
		}
		artifact = ociArtifact
		if a.OCIImporter != nil {
			layoutPath, pathErr := FileArtifactPath(ociArtifact)
			if pathErr != nil {
				return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, pathErr)
			}
			imageRef := publication.Owner.ImageRef
			importer := *a.OCIImporter
			importer.Address = publication.Owner.ImportRuntime.Address
			importer.Namespace = publication.Owner.ImportRuntime.Namespace
			importer.StagingDir = publication.Owner.Staging.Import
			finish := beginStage("oci_import")
			importErr := importer.Import(operationCtx, filepath.Dir(layoutPath), imageRef)
			finish(importErr)
			if importErr != nil {
				return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, importErr)
			}
			restoreImageRef = imageRef
		}
	}
	if a.RestoreArtifactRoot != "" {
		if a.RestoreManifestInput == nil {
			return a.fail(ctx, snapshot, ErrorCapabilityUnsupported, fmt.Errorf("restore artifact root configured without a manifest input provider"))
		}
		finish := beginStage("manifest_input")
		input, inputErr := a.RestoreManifestInput(operationCtx, checkpointDir, snapshot, pod, fingerprint)
		finish(inputErr)
		if inputErr != nil {
			code := ErrorRuntimeIncompatible
			var capability *RestoreCapabilityError
			if errors.As(inputErr, &capability) {
				code = ErrorCapabilityUnsupported
			}
			return failLocalPublication(code, inputErr)
		}
		finish = beginStage("manifest_build")
		manifest, rawManifest, manifestDigest, inputErr := buildRestoreManifest(operationCtx, input, beginStage)
		finish(inputErr)
		if inputErr != nil {
			return failLocalPublication(ErrorArtifactUploadFailed, inputErr)
		}
		publication.ManifestDigest = manifestDigest
		finish = beginStage("manifest_seal")
		sealErr := journal.Save(operationCtx, publication)
		finish(sealErr)
		if sealErr != nil {
			return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, sealErr)
		}
		finish = beginStage("resolver_staging")
		restoreManifestDigest, _, inputErr = stagePreparedRestoreArtifacts(operationCtx, a.RestoreArtifactRoot, checkpointDir, input, manifest, rawManifest, manifestDigest, &publication)
		finish(inputErr)
		if inputErr != nil {
			return failLocalPublication(ErrorArtifactUploadFailed, inputErr)
		}
	}
	publication.PublisherFinished = true
	if err := journal.Save(operationCtx, publication); err != nil {
		return a.fail(ctx, snapshot, ErrorArtifactUploadFailed, err)
	}
	return a.succeed(ctx, snapshot, pod, artifact, fingerprint, restoreManifestDigest, restoreImageRef, checkpointProcessArgs(checkpointDir))
}

func classifyCheckpointError(err error) string {
	if err == nil {
		return ErrorCheckpointFailed
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "not supported") || strings.Contains(message, "unsupported") {
		return ErrorCapabilityUnsupported
	}
	return ErrorCheckpointFailed
}

var errSourceNotOnNode = fmt.Errorf("source Pod is not assigned to this node")

func (a *Agent) claim(ctx context.Context, observed *sandboxv1alpha1.SandboxSnapshot, now time.Time) (*sandboxv1alpha1.SandboxSnapshot, bool, error) {
	latest := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.Client.Get(ctx, types.NamespacedName{Namespace: observed.Namespace, Name: observed.Name}, latest); err != nil {
		return nil, false, err
	}
	if latest.UID != observed.UID || latest.Generation != observed.Generation || !latest.DeletionTimestamp.IsZero() || latest.Spec.Policy.Type != sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot || latest.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting {
		return latest, false, nil
	}
	if !a.acceptsSnapshot(latest) {
		return latest, false, nil
	}
	if latest.Status.SourceNodeName != "" && latest.Status.SourceNodeName != a.NodeName {
		return latest, false, nil
	}
	// CR delivery is at least once. Any persisted part of an operation may
	// describe a checkpoint whose result was lost, even for this agent UID.
	// Reconcile that outcome instead of renewing its lease and replaying it.
	annotations := latest.GetAnnotations()
	for _, key := range []string{ClaimAgentAnnotation, ClaimOperationAnnotation, ClaimDeadlineAnnotation} {
		if annotations[key] != "" {
			return latest, false, nil
		}
	}
	// DaemonSet agents all observe the same CR. Select the source node before
	// the CAS write, otherwise a non-source agent can strand its operation.
	source, err := a.sourcePod(ctx, latest)
	if err != nil {
		if err == errSourceNotOnNode {
			return latest, false, nil
		}
		// Do not persist a claim until the source Pod is positively
		// identified. A missing or temporarily unreadable source must remain
		// retryable instead of stranding the operation behind a claim.
		return nil, false, err
	}
	workloadID, err := runningTaskID(source)
	if err != nil || source.UID == "" {
		return nil, false, fmt.Errorf("cannot claim source Pod identity: %v", err)
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	operationID := fmt.Sprintf("%s-%d", latest.UID, latest.Generation)
	annotations[ClaimAgentAnnotation] = a.agentUID()
	annotations[ClaimOperationAnnotation] = operationID
	annotations[ClaimDeadlineAnnotation] = now.Add(a.timeout()).UTC().Format(time.RFC3339Nano)
	annotations[ClaimSourcePodAnnotation] = source.Name
	annotations[ClaimSourceUIDAnnotation] = string(source.UID)
	annotations[ClaimSourceTaskAnnotation] = workloadID
	annotations[ClaimNodeAnnotation] = a.NodeName
	latest.SetAnnotations(annotations)
	if err := a.Client.Update(ctx, latest); err != nil {
		if apierrors.IsConflict(err) {
			return latest, false, nil
		}
		return nil, false, err
	}
	return latest, true, nil
}

func (a *Agent) acceptsSnapshot(snapshot *sandboxv1alpha1.SandboxSnapshot) bool {
	if a.Namespace != "" && snapshot.Namespace != a.Namespace {
		return false
	}
	if len(a.RuntimeClassAllowList) == 0 {
		return true
	}
	for _, runtimeClass := range a.RuntimeClassAllowList {
		if runtimeClass == snapshot.Spec.RuntimeClassName {
			return true
		}
	}
	return false
}

func (a *Agent) sourcePod(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) (*corev1.Pod, error) {
	reader := a.readClient()
	if name := snapshot.Annotations[ClaimSourcePodAnnotation]; name != "" {
		pod := &corev1.Pod{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: name}, pod); err != nil {
			return nil, err
		}
		task, err := runningTaskID(pod)
		if err != nil || string(pod.UID) != snapshot.Annotations[ClaimSourceUIDAnnotation] || task != snapshot.Annotations[ClaimSourceTaskAnnotation] || pod.Status.Phase != corev1.PodRunning || pod.Spec.NodeName != a.NodeName {
			return nil, fmt.Errorf("claimed source Pod or workload identity changed")
		}
		return pod, nil
	}
	if snapshot.Status.SourcePodName != "" {
		pod := &corev1.Pod{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Status.SourcePodName}, pod); err != nil {
			return nil, fmt.Errorf("get recorded source Pod %s: %w", snapshot.Status.SourcePodName, err)
		}
		if snapshot.Status.SourcePodUID == "" || string(pod.UID) != snapshot.Status.SourcePodUID {
			return nil, fmt.Errorf("recorded source Pod UID does not match")
		}
		if pod.Spec.NodeName != a.NodeName {
			return nil, errSourceNotOnNode
		}
		if pod.Status.Phase != corev1.PodRunning {
			return nil, fmt.Errorf("recorded source Pod %s is not running", snapshot.Status.SourcePodName)
		}
		return pod, nil
	}
	if snapshot.Spec.SandboxName == "" {
		return nil, fmt.Errorf("snapshot source sandbox is empty")
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(snapshot.Namespace), client.MatchingLabels{"batch-sandbox.sandbox.opensandbox.io/name": snapshot.Spec.SandboxName}); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == a.NodeName && pod.Status.Phase == corev1.PodRunning {
			return pod, nil
		}
	}
	for i := range pods.Items {
		if pods.Items[i].Status.Phase == corev1.PodRunning {
			return nil, errSourceNotOnNode
		}
	}
	return nil, fmt.Errorf("no running source Pod for sandbox %s", snapshot.Spec.SandboxName)
}

func (a *Agent) readClient() client.Reader {
	if a.APIReader != nil {
		return a.APIReader
	}
	return a.Client
}

func runningTaskID(pod *corev1.Pod) (string, error) {
	if len(pod.Spec.Containers) != 1 {
		return "", fmt.Errorf("source Pod %s requires exactly one workload container", pod.Name)
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != pod.Spec.Containers[0].Name || status.State.Running == nil || !strings.HasPrefix(status.ContainerID, "containerd://") {
			continue
		}
		id := strings.TrimPrefix(status.ContainerID, "containerd://")
		if id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("source Pod %s has no running containerd task", pod.Name)
}

func (a *Agent) taskID(ctx context.Context, pod *corev1.Pod) (string, error) {
	if a.ResolveTaskID != nil {
		return a.ResolveTaskID(ctx, pod)
	}
	resolver, err := DialCRISandboxResolver(ctx, a.containerdSocket())
	if err != nil {
		return "", err
	}
	defer func() {
		if closer, ok := resolver.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}()
	return resolver.SandboxTaskID(ctx, pod.Namespace, pod.Name, string(pod.UID))
}

func (a *Agent) succeed(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot, pod *corev1.Pod, artifact ArtifactRef, fingerprint *sandboxv1alpha1.RuntimeFingerprint, restoreManifestDigest, restoreImageRef string, workloadProcessArgs []string) error {
	// The prebuilt-restore-Pod fast path (OSEP-0015 restore latency) builds its
	// gated Pod from Status.RestoreWorkloadTemplate. The Rootfs path records it
	// in the controller's handlePending; the VM path leaves Pending resolution
	// to this agent, so it must record the same source template here, otherwise
	// warmmapping never prebuilds a restore Pod for VM snapshots.
	workloadTemplate := a.sourceWorkloadTemplate(ctx, snapshot)
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.SandboxSnapshot{}
		if err := a.Client.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Name}, latest); err != nil {
			return err
		}
		if !a.claimStillOwned(latest, snapshot) {
			return nil
		}
		latest.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseSucceed
		latest.Status.SourcePodName = pod.Name
		latest.Status.SourceNodeName = pod.Spec.NodeName
		latest.Status.SourcePodUID = string(pod.UID)
		latest.Status.ArtifactURI = artifact.URI
		latest.Status.ArtifactSizeBytes = artifact.SizeBytes
		latest.Status.ArchiveSha256 = artifact.Digest
		latest.Status.ArtifactMediaType = artifact.MediaType
		latest.Status.RestoreManifestDigest = restoreManifestDigest
		latest.Status.RestoreImageRef = restoreImageRef
		latest.Status.WorkloadProcessArgs = workloadProcessArgs
		latest.Status.RuntimeFingerprint = fingerprint
		latest.Status.Resources = podResources(pod)
		if workloadTemplate != nil {
			latest.Status.RestoreWorkloadTemplate = workloadTemplate.DeepCopy()
		}
		setAgentConditions(&latest.Status, true, "SnapshotReady", "VM checkpoint artifact is ready")
		return a.Client.Status().Update(ctx, latest)
	})
}

// sourceWorkloadTemplate resolves the source BatchSandbox template so a VM
// snapshot records the same RestoreWorkloadTemplate the Rootfs path persists in
// the controller. A missing BatchSandbox or template is non-fatal: the snapshot
// still succeeds, only the prebuilt-restore-Pod fast path is skipped and restore
// falls back to the deterministic Pod creation.
func (a *Agent) sourceWorkloadTemplate(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot) *corev1.PodTemplateSpec {
	if a.readClient() == nil || strings.TrimSpace(snapshot.Spec.SandboxName) == "" {
		return nil
	}
	bs := &sandboxv1alpha1.BatchSandbox{}
	if err := a.readClient().Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Spec.SandboxName}, bs); err != nil {
		return nil
	}
	return bs.Spec.Template
}

func (a *Agent) fail(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot, code string, cause error) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &sandboxv1alpha1.SandboxSnapshot{}
		if err := a.Client.Get(ctx, types.NamespacedName{Namespace: snapshot.Namespace, Name: snapshot.Name}, latest); err != nil {
			return err
		}
		if !a.claimStillOwned(latest, snapshot) {
			return nil
		}
		latest.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
		latest.Status.ErrorCode = code
		setAgentConditions(&latest.Status, false, code, cause.Error())
		return a.Client.Status().Update(ctx, latest)
	})
}

func (a *Agent) claimStillOwned(latest, original *sandboxv1alpha1.SandboxSnapshot) bool {
	if latest.UID != original.UID || latest.Generation != original.Generation || !latest.DeletionTimestamp.IsZero() || latest.Spec.Policy.Type != sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot || latest.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting {
		return false
	}
	if latest.Annotations[ClaimAgentAnnotation] != a.agentUID() || original.Annotations[ClaimAgentAnnotation] != a.agentUID() {
		return false
	}
	operationID := original.Annotations[ClaimOperationAnnotation]
	deadline := original.Annotations[ClaimDeadlineAnnotation]
	sourcePod := original.Annotations[ClaimSourcePodAnnotation]
	sourceUID := original.Annotations[ClaimSourceUIDAnnotation]
	sourceTask := original.Annotations[ClaimSourceTaskAnnotation]
	if operationID == "" || sourcePod == "" || sourceUID == "" || sourceTask == "" || latest.Annotations[ClaimOperationAnnotation] != operationID || latest.Annotations[ClaimDeadlineAnnotation] != deadline || latest.Annotations[ClaimSourcePodAnnotation] != sourcePod || latest.Annotations[ClaimSourceUIDAnnotation] != sourceUID || latest.Annotations[ClaimSourceTaskAnnotation] != sourceTask {
		return false
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, deadline)
	return err == nil && a.clock().Before(expiresAt)
}

func setAgentConditions(status *sandboxv1alpha1.SandboxSnapshotStatus, ready bool, reason, message string) {
	status.Conditions = []sandboxv1alpha1.SandboxSnapshotCondition{{Type: sandboxv1alpha1.SandboxSnapshotConditionReady, Status: sandboxv1alpha1.ConditionFalse, Reason: reason, Message: message, LastTransitionTime: ptrTime(metav1.Now())}}
	if ready {
		status.Conditions[0].Status = sandboxv1alpha1.ConditionTrue
	}
	if !ready {
		status.Conditions = append(status.Conditions, sandboxv1alpha1.SandboxSnapshotCondition{Type: sandboxv1alpha1.SandboxSnapshotConditionFailed, Status: sandboxv1alpha1.ConditionTrue, Reason: reason, Message: message, LastTransitionTime: ptrTime(metav1.Now())})
	}
}

func podResources(pod *corev1.Pod) *sandboxv1alpha1.ResourceSpec {
	if len(pod.Spec.Containers) == 0 {
		return nil
	}
	c := pod.Spec.Containers[0]
	cpu, memory := resource.Quantity{}, resource.Quantity{}
	if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
		cpu = q
	}
	if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
		memory = q
	}
	if cpu.IsZero() {
		cpu = c.Resources.Limits[corev1.ResourceCPU]
	}
	if memory.IsZero() {
		memory = c.Resources.Limits[corev1.ResourceMemory]
	}
	if cpu.IsZero() && memory.IsZero() {
		return nil
	}
	return &sandboxv1alpha1.ResourceSpec{CPU: cpu.MilliValue(), Memory: memory.Value() / (1024 * 1024)}
}

func (a *Agent) clock() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now().UTC()
}
func (a *Agent) agentUID() string {
	if a.AgentPodUID != "" {
		return a.AgentPodUID
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		return host
	}
	return "checkpoint-agent"
}
func (a *Agent) scratchDir() string {
	if a.ScratchDir != "" {
		return a.ScratchDir
	}
	return "/var/lib/opensandbox/checkpoint-agent"
}
func (a *Agent) containerdSocket() string {
	if a.ContainerdSocket != "" {
		return a.ContainerdSocket
	}
	return DefaultContainerdSocket
}
func (a *Agent) containerdStateDir() string {
	if a.ContainerdStateDir != "" {
		return a.ContainerdStateDir
	}
	return DefaultContainerdStateDir
}
func (a *Agent) containerdNamespace() string {
	if a.ContainerdNamespace != "" {
		return a.ContainerdNamespace
	}
	return "k8s.io"
}
func (a *Agent) timeout() time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	return 15 * time.Minute
}
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
func ptrTime(v metav1.Time) *metav1.Time { return &v }
