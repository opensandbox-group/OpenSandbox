package controller

import (
	"context"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

func (r *SandboxSnapshotReconciler) handleVMSnapshotDeletion(ctx context.Context, observed *sandboxv1alpha1.SandboxSnapshot) (ctrl.Result, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	current := &sandboxv1alpha1.SandboxSnapshot{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if current.UID != observed.UID || current.Generation != observed.Generation || current.DeletionTimestamp.IsZero() || !isVMSnapshotPolicy(current) {
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(current, SandboxSnapshotFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.requestWarmDeletion(ctx, reader, current); err != nil {
		return ctrl.Result{}, err
	}
	inUse, err := snapshotuse.HasConsumers(ctx, reader, current)
	if err != nil {
		return ctrl.Result{}, err
	}
	if inUse || (snapshotuse.RequiresNodeCleanup(current) && !snapshotuse.CleanupAcknowledged(current, time.Now())) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	base := current.DeepCopy()
	controllerutil.RemoveFinalizer(current, SandboxSnapshotFinalizer)
	if err := r.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}
