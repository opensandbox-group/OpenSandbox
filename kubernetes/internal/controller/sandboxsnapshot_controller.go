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
	"text/template"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)

const (
	sandboxSnapshotFinalizer = "sandboxsnapshot.sandbox.opensandbox.io/cleanup"

	defaultCommitJobTimeout  = 10 * time.Minute
	defaultUnpauseJobTimeout = 60 * time.Second

	// DefaultCommitJobBackoffLimit bounds commit/push retries so stable failures
	// surface as snapshot failures within the pause/resume e2e timeout window while
	// still tolerating a few transient job failures.
	DefaultCommitJobBackoffLimit int32 = 3

	// maxUnpauseRecoveryAttempts bounds node-level recovery Job retries when a
	// commit Job fails after potentially freezing the source workload.
	maxUnpauseRecoveryAttempts = 3

	// maxUnpauseCreateFailures bounds consecutive API-level unpause Job Create
	// failures (such as ResourceQuota or admission rejections) per recovery attempt.
	maxUnpauseCreateFailures = 3

	maxUnpauseErrorAnnotationBytes = 512

	reasonCommitJobFailed          = "CommitJobFailed"
	reasonUnpauseRecoveryExhausted = "UnpauseRecoveryExhausted"
	reasonInvalidUnpauseContract   = "InvalidUnpauseContract"

	unpauseRecoveryRequeueInterval = time.Second

	defaultTTLSecondsAfterFinished = 300

	commitJobContainerName = "commit"

	ContainerdSocketPath = "/var/run/containerd/containerd.sock"

	// containerdFIFODir is available to image-committer implementations that
	// use containerd task exec with FIFO-backed process I/O.
	containerdFIFODir = "/run/containerd/fifo"

	labelSandboxSnapshotName = "sandbox.opensandbox.io/sandbox-snapshot-name"

	annotationUnpauseFailedAttempts    = "sandbox.opensandbox.io/unpause-failed-attempts"
	annotationUnpauseCreateFailures    = "sandbox.opensandbox.io/unpause-create-failures"
	annotationUnpauseRecoveryStartedAt = "sandbox.opensandbox.io/unpause-recovery-started-at"
	annotationUnpauseLastError         = "sandbox.opensandbox.io/unpause-last-error"
	annotationUnpauseSourcePodUID      = "sandbox.opensandbox.io/unpause-source-pod-uid"
	annotationUnpauseFailureMessage    = "sandbox.opensandbox.io/unpause-failure-message"
	annotationUnpauseJobAttempt        = "sandbox.opensandbox.io/unpause-attempt"
)

// Snapshot reconciliation owns image commit jobs, not sandbox scaling or resume orchestration.
type SandboxSnapshotReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// APIReader reads straight from the API server, bypassing the informer
	// cache. It is required when a cached read can be stale (for example the
	// commit Pod status that lags behind the commit Job status).
	APIReader client.Reader

	// ImageCommitterImage is the image used for commit and unpause Jobs.
	ImageCommitterImage string

	// ContainerdSocketPath is the host containerd socket mounted into image-committer Jobs.
	ContainerdSocketPath string

	CommitJobTimeout time.Duration

	SnapshotRegistry string

	// SnapshotImageURITemplate overrides image naming; nil uses DefaultSnapshotImageURITemplate.
	SnapshotImageURITemplate *template.Template

	// SnapshotPushSecret is the K8s Secret name for pushing to registry (from Controller Manager startup params)
	SnapshotPushSecret string

	// ImageCommitterPullSecret is the K8s Secret name used to pull the image-committer image in commit Jobs.
	// Required when imageCommitterImage lives in a private registry.
	ImageCommitterPullSecret string

	// ImageCommitterPodTemplate overlays operator-controlled commit Job Pod settings.
	ImageCommitterPodTemplate *corev1.PodTemplateSpec

	// SnapshotRegistryInsecure controls whether image-committer uses insecure registry mode.
	SnapshotRegistryInsecure bool

	nowFunc func() time.Time
}

// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=sandboxsnapshots,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=sandboxsnapshots/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=sandboxsnapshots/finalizers,verbs=update
// +kubebuilder:rbac:groups=sandbox.opensandbox.io,resources=batchsandboxes,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch

func (r *SandboxSnapshotReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := logf.FromContext(ctx)
	start := time.Now()
	defer func() {
		log.Info("Reconcile finished", "duration", time.Since(start).String(), "requeueAfter", result.RequeueAfter.String(), "error", retErr)
	}()

	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	if err := r.Get(ctx, req.NamespacedName, snapshot); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !snapshot.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, snapshot)
	}

	if !controllerutil.ContainsFinalizer(snapshot, sandboxSnapshotFinalizer) {
		if err := utils.UpdateFinalizer(r.Client, snapshot, utils.AddFinalizerOpType, sandboxSnapshotFinalizer); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Millisecond * 100}, nil
	}

	// ACK generation immediately to prevent re-entry
	generation := snapshot.Generation
	if generation > snapshot.Status.ObservedGeneration {
		if err := r.ackGeneration(ctx, snapshot); err != nil {
			return ctrl.Result{}, err
		}
		// Re-fetch after ACK
		if err := r.Get(ctx, req.NamespacedName, snapshot); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Dispatch by phase
	switch snapshot.Status.Phase {
	case "", sandboxv1alpha1.SandboxSnapshotPhasePending:
		return r.handlePending(ctx, snapshot)
	case sandboxv1alpha1.SandboxSnapshotPhaseCommitting:
		return r.handleCommitting(ctx, snapshot)
	case sandboxv1alpha1.SandboxSnapshotPhaseSucceed:
		// Succeed: nothing more to do, BatchSandbox Controller handles completion
		return ctrl.Result{}, nil
	case sandboxv1alpha1.SandboxSnapshotPhaseFailed:
		// Failed: wait for BatchSandbox Controller to handle recovery
		return ctrl.Result{}, nil
	default:
		log.Info("Unknown phase, treating as Pending", "phase", snapshot.Status.Phase)
		return r.handlePending(ctx, snapshot)
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxSnapshotReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.SandboxSnapshot{}).
		Owns(&batchv1.Job{}).
		Named("sandboxsnapshot").
		Complete(r)
}
