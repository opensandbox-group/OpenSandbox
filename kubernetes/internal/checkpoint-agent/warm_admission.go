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
	"slices"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

var errWarmRetainedYield = errors.New("warm retained verification yielded to foreground work")

type warmRetainedRead struct {
	cancel context.CancelCauseFunc
}

// Register before listing: an earlier event is covered by the authoritative
// list; a later event cancels this context. Only the completed Ready read group
// uses this admission, never runtime mutation, recovery or cleanup.
func (w *WarmAgent) beginRetainedRead(parent context.Context, owner WarmOwner) (context.Context, func(), error) {
	ctx, cancel := context.WithCancelCause(parent)
	read := &warmRetainedRead{cancel: cancel}
	w.retainedMu.Lock()
	if w.retainedReads == nil {
		w.retainedReads = make(map[*warmRetainedRead]struct{})
	}
	w.retainedReads[read] = struct{}{}
	w.retainedMu.Unlock()
	release := func() {
		w.retainedMu.Lock()
		delete(w.retainedReads, read)
		w.retainedMu.Unlock()
		cancel(nil)
	}
	var opts []client.ListOption
	if w.Checkpoint.Namespace != "" {
		opts = append(opts, client.InNamespace(w.Checkpoint.Namespace))
	}
	mappings := &sandboxv1alpha1.WarmMappingList{}
	err := w.Checkpoint.APIReader.List(ctx, mappings, opts...)
	if err == nil {
		for i := range mappings.Items {
			m := &mappings.Items[i]
			if w.ownsMapping(m) && warmForegroundPending(m) {
				cancel(errWarmRetainedYield)
				break
			}
		}
	}
	if parent.Err() != nil {
		err = parent.Err()
	} else if errors.Is(context.Cause(ctx), errWarmRetainedYield) {
		err = errWarmRetainedYield
		log.FromContext(parent).Info("warm retained verification yielded", "mappingUID", owner.Identity.CRUID, "operationID", owner.Identity.OperationID, "boundary", "admission")
	} else if err == nil {
		err = contextError(ctx)
	}
	if err != nil {
		release()
		return ctx, func() {}, err
	}
	return ctx, release, nil
}

func warmForegroundPending(m *sandboxv1alpha1.WarmMapping) bool {
	if !m.DeletionTimestamp.IsZero() {
		return slices.Contains(m.Finalizers, snapshotuse.WarmConsumerFinalizer)
	}
	if m.Status.Binding != nil && warmNeedsCleanup(m) {
		return true
	}
	if m.Status.Phase == sandboxv1alpha1.WarmMappingPhaseReady {
		return m.Status.CleanupPending
	}
	// Historical uncertain failures still reconcile normally, but must not
	// permanently prevent every retained verification from entering.
	return m.Status.Phase != sandboxv1alpha1.WarmMappingPhaseFailed
}

// Notification never waits for a reader and never filters ordinary queueing.
// The executor joins its readers before unregistering and returning the worker.
func (w *WarmAgent) foregroundEvents() predicate.Predicate {
	notify := func(current, old client.Object) bool {
		m, ok := current.(*sandboxv1alpha1.WarmMapping)
		if !ok || m == nil || !warmForegroundPending(m) {
			return true
		}
		owned := w.ownsMapping(m)
		if prior, ok := old.(*sandboxv1alpha1.WarmMapping); ok && prior != nil {
			owned = owned || w.ownsMapping(prior)
		}
		if owned {
			w.retainedMu.Lock()
			for read := range w.retainedReads {
				read.cancel(errWarmRetainedYield)
			}
			w.retainedMu.Unlock()
		}
		return true
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return notify(e.Object, nil) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return notify(e.ObjectNew, e.ObjectOld) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return notify(e.Object, nil) },
		GenericFunc: func(e event.GenericEvent) bool { return notify(e.Object, nil) },
	}
}
