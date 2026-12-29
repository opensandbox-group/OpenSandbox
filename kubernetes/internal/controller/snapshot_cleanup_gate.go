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
	if !controllerutil.ContainsFinalizer(current, sandboxSnapshotFinalizer) {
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
	controllerutil.RemoveFinalizer(current, sandboxSnapshotFinalizer)
	if err := r.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}
