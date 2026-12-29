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
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func createWarmForeground(t *testing.T, w *WarmAgent, ready *sandboxv1alpha1.WarmMapping) *sandboxv1alpha1.WarmMapping {
	t.Helper()
	m := ready.DeepCopy()
	m.Name, m.UID, m.ResourceVersion = "warm-next", "warm-next-uid", ""
	m.Finalizers = nil
	m.Status = sandboxv1alpha1.WarmMappingStatus{}
	require.NoError(t, w.Checkpoint.Client.Create(context.Background(), m))
	return m
}

// Starting the full retained read group despite an already queued new request
// wastes that request's absolute budget and must break this test.
func TestWarmRetainedDefersToAlreadyPendingMapping(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	before := executorRecord(t, w, ready)
	createWarmForeground(t, w, ready)
	entered := false
	w.MeasureRuntime = func(context.Context, string) (WarmRuntimeMeasurement, error) {
		entered = true
		return WarmRuntimeMeasurement{}, errors.New("retained reader started while foreground was pending")
	}
	result, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.False(t, entered)
	current := executorMapping(t, w, client.ObjectKeyFromObject(ready))
	require.Equal(t, ready.Status, current.Status)
	require.Equal(t, ready.ResourceVersion, current.ResourceVersion)
	require.Equal(t, before, executorRecord(t, w, current))
}

// Admission read failure is not evidence of artifact corruption. It must
// retry without publishing Failed or touching the sealed operation.
func TestWarmRetainedAdmissionListFailurePreservesReady(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	before := executorRecord(t, w, ready)
	w.Checkpoint.APIReader = interceptor.NewClient(w.Checkpoint.Client.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("injected authoritative admission list failure")
		},
	})
	_, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
	require.ErrorContains(t, err, "injected authoritative admission list failure")
	current := executorMapping(t, w, client.ObjectKeyFromObject(ready))
	require.Equal(t, ready.Status, current.Status)
	require.Equal(t, ready.ResourceVersion, current.ResourceVersion)
	require.Equal(t, before, executorRecord(t, w, current))
}

// A foreground event must cancel both actual readers and join them before
// returning the worker, while leaving the previous Ready receipt intact.
func TestWarmRetainedYieldsAndJoinsForForegroundEvent(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	before := executorRecord(t, w, ready)
	publicationGate := newWarmReadyGate(t, nil, true)
	runtimeGate := newWarmReadyGate(t, nil, true)
	measure := w.MeasureRuntime
	w.MeasureRuntime = func(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
		if err := publicationGate.run(ctx); err != nil {
			return WarmRuntimeMeasurement{}, err
		}
		return measure(ctx, class)
	}
	originalContent := w.Runtime.Content
	w.Runtime.Content = &warmReadyContentClient{ContentClient: originalContent, before: runtimeGate.run}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := w.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
		done <- err
	}()
	defer func() { publicationGate.unblock(); runtimeGate.unblock(); cancel(); <-finished }()
	awaitWarmReady(t, publicationGate.entered, "retained publication reader")
	awaitWarmReady(t, runtimeGate.entered, "retained runtime reader")
	next := createWarmForeground(t, w, ready)
	require.True(t, w.foregroundEvents().Create(event.CreateEvent{Object: next}), "normal queue admission was filtered")
	awaitWarmReady(t, publicationGate.canceled, "foreground canceling publication")
	awaitWarmReady(t, runtimeGate.canceled, "foreground canceling runtime")
	select {
	case err := <-done:
		t.Fatalf("worker returned before both canceled readers exited: %v", err)
	default:
	}
	publicationGate.unblock()
	awaitWarmReady(t, publicationGate.exited, "publication joined")
	select {
	case err := <-done:
		t.Fatalf("worker returned while runtime reader was still active: %v", err)
	default:
	}
	runtimeGate.unblock()
	require.NoError(t, awaitWarmReady(t, done, "yielded Reconcile"))
	current := executorMapping(t, w, client.ObjectKeyFromObject(ready))
	require.Equal(t, ready.Status, current.Status)
	require.Equal(t, ready.ResourceVersion, current.ResourceVersion)
	require.Equal(t, before, executorRecord(t, w, current))
	require.Len(t, store.images, 2)
	require.Contains(t, store.leases, ready.Status.LeaseID)
	w.MeasureRuntime, w.Runtime.Content = measure, originalContent
	_, err := w.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(next)})
	require.NoError(t, err)
	newReady := executorMapping(t, w, client.ObjectKeyFromObject(next))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, newReady.Status.Phase)
	require.True(t, next.CreationTimestamp.Add(900*time.Second).Equal(newReady.Status.Deadline.Time))
	require.Equal(t, ready.Status, executorMapping(t, w, client.ObjectKeyFromObject(ready)).Status)
}

// Startup and event-before-registration races require an authoritative list
// over exactly the namespaces owned by the configured watcher.
func TestWarmRetainedAdmissionOwnershipScope(t *testing.T) {
	for _, mode := range []string{"global-cross-namespace", "configured-other-namespace", "other-node", "historical-uncertain-failed"} {
		t.Run(mode, func(t *testing.T) {
			w, request, _ := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(context.Background(), request))
			ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
			m := ready.DeepCopy()
			m.Name, m.UID, m.ResourceVersion, m.Finalizers = "warm-existing", "warm-existing-uid", "", nil
			m.Status = sandboxv1alpha1.WarmMappingStatus{}
			deferRead := mode == "global-cross-namespace"
			switch mode {
			case "global-cross-namespace":
				w.Checkpoint.Namespace = ""
				m.Namespace = "another-namespace"
			case "configured-other-namespace":
				w.Checkpoint.Namespace = ready.Namespace
				m.Namespace = "another-namespace"
			case "other-node":
				m.Spec.NodeName = "node-219"
			case "historical-uncertain-failed":
				m.Status = *ready.Status.DeepCopy()
				m.Status.Phase, m.Status.CleanupPending = sandboxv1alpha1.WarmMappingPhaseFailed, true
			}
			require.NoError(t, w.Checkpoint.Client.Create(context.Background(), m))
			// Creation deliberately occurs before registration; no watch callback.
			_, release, err := w.beginRetainedRead(context.Background(), executorRecord(t, w, ready).Owner)
			defer release()
			if deferRead {
				require.ErrorIs(t, err, errWarmRetainedYield)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWarmRetainedForegroundEventScope(t *testing.T) {
	for _, mode := range []string{"ready-status", "foreign-node", "outside-namespace", "historical-failed", "create", "generic", "delete", "spec-change", "migrated-update"} {
		t.Run(mode, func(t *testing.T) {
			w, request, _ := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(context.Background(), request))
			ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
			w.Checkpoint.Namespace = ready.Namespace
			ctx, release, err := w.beginRetainedRead(context.Background(), executorRecord(t, w, ready).Owner)
			require.NoError(t, err)
			defer release()
			next := ready.DeepCopy()
			next.Name, next.UID = "warm-event", "warm-event-uid"
			next.Status = sandboxv1alpha1.WarmMappingStatus{}
			shouldYield := true
			switch mode {
			case "ready-status":
				next = ready.DeepCopy()
				shouldYield = false
			case "foreign-node":
				next.Spec.NodeName, shouldYield = "node-219", false
			case "outside-namespace":
				next.Namespace, shouldYield = "another-namespace", false
			case "historical-failed":
				next.Status = *ready.Status.DeepCopy()
				next.Status.Phase, next.Status.CleanupPending = sandboxv1alpha1.WarmMappingPhaseFailed, true
				shouldYield = false
			case "delete":
				next = ready.DeepCopy()
				now := ready.CreationTimestamp.DeepCopy()
				next.DeletionTimestamp = now
			case "spec-change", "migrated-update":
				next = ready.DeepCopy()
				next.Generation++
				next.Spec.SnapshotName = "different-source"
				if mode == "migrated-update" {
					next.Spec.NodeName, next.Status.NodeName = "node-219", "node-219"
				}
			}
			p := w.foregroundEvents()
			var accepted bool
			if mode == "generic" {
				accepted = p.Generic(event.GenericEvent{Object: next})
			} else if mode == "delete" {
				accepted = p.Delete(event.DeleteEvent{Object: next})
			} else if mode == "spec-change" || mode == "migrated-update" || mode == "ready-status" {
				accepted = p.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: next})
			} else {
				accepted = p.Create(event.CreateEvent{Object: next})
			}
			require.True(t, accepted, "notification must preserve ordinary queueing")
			if shouldYield {
				require.ErrorIs(t, context.Cause(ctx), errWarmRetainedYield)
			} else {
				require.NoError(t, ctx.Err())
			}
		})
	}
}

// Registration must precede the API list, and an event canceling the list
// must be recognized as yield rather than an artifact failure or leaked read.
func TestWarmRetainedEventDuringAdmissionList(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	base := w.Checkpoint.Client.(client.WithWatch)
	w.Checkpoint.APIReader = interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			next := ready.DeepCopy()
			next.Name, next.UID = "warm-during-list", "warm-during-list-uid"
			next.Status = sandboxv1alpha1.WarmMappingStatus{}
			require.True(t, w.foregroundEvents().Create(event.CreateEvent{Object: next}))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			return ctx.Err()
		},
	})
	_, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
	require.NoError(t, err)
	require.Equal(t, ready.Status, executorMapping(t, w, client.ObjectKeyFromObject(ready)).Status)
	w.Checkpoint.APIReader = base
	ctx, release, err := w.beginRetainedRead(context.Background(), executorRecord(t, w, ready).Owner)
	require.NoError(t, err)
	defer release()
	require.NoError(t, ctx.Err(), "previous cancellation leaked into a new verification")
}

// The child's first cancellation cause remains yield even if its parent later
// stops. Returning a successful retry would swallow shutdown or budget expiry.
func TestWarmRetainedParentStopDuringAdmissionWinsOverYield(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			w, request, _ := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(context.Background(), request))
			ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
			before := executorRecord(t, w, ready)
			parent, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			want := context.DeadlineExceeded
			if mode == "cancel" {
				want = context.Canceled
			}
			w.Checkpoint.APIReader = interceptor.NewClient(w.Checkpoint.Client.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
					next := ready.DeepCopy()
					next.Status = sandboxv1alpha1.WarmMappingStatus{}
					require.True(t, w.foregroundEvents().Create(event.CreateEvent{Object: next}))
					require.ErrorIs(t, context.Cause(ctx), errWarmRetainedYield)
					if mode == "cancel" {
						cancel()
					}
					<-parent.Done()
					return ctx.Err()
				},
			})
			_, err := w.Reconcile(parent, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
			require.ErrorIs(t, err, want)
			require.NotErrorIs(t, err, errWarmRetainedYield)
			current := executorMapping(t, w, client.ObjectKeyFromObject(ready))
			require.Equal(t, ready.Status, current.Status)
			require.Equal(t, before, executorRecord(t, w, current))
		})
	}
}

func TestWarmRetainedParentStopDuringJoinWinsOverYield(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(context.Background(), request))
			ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
			before := executorRecord(t, w, ready)
			publicationGate, runtimeGate := newWarmReadyGate(t, nil, true), newWarmReadyGate(t, nil, true)
			measure := w.MeasureRuntime
			w.MeasureRuntime = func(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
				if err := publicationGate.run(ctx); err != nil {
					return WarmRuntimeMeasurement{}, err
				}
				return measure(ctx, class)
			}
			w.Runtime.Content = &warmReadyContentClient{ContentClient: w.Runtime.Content, before: runtimeGate.run}
			parent, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done, finished := make(chan error, 1), make(chan struct{})
			go func() {
				defer close(finished)
				_, err := w.Reconcile(parent, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
				done <- err
			}()
			defer func() { publicationGate.unblock(); runtimeGate.unblock(); cancel(); <-finished }()
			awaitWarmReady(t, publicationGate.entered, "retained publication")
			awaitWarmReady(t, runtimeGate.entered, "retained runtime")
			next := createWarmForeground(t, w, ready)
			require.True(t, w.foregroundEvents().Create(event.CreateEvent{Object: next}))
			awaitWarmReady(t, publicationGate.canceled, "publication yield")
			awaitWarmReady(t, runtimeGate.canceled, "runtime yield")
			want := context.DeadlineExceeded
			if mode == "cancel" {
				want = context.Canceled
				cancel()
			}
			awaitWarmReady(t, parent.Done(), "parent stop after yield")
			select {
			case err := <-done:
				t.Fatalf("worker returned before canceled readers joined: %v", err)
			default:
			}
			publicationGate.unblock()
			awaitWarmReady(t, publicationGate.exited, "publication join")
			select {
			case err := <-done:
				t.Fatalf("worker returned before runtime reader joined: %v", err)
			default:
			}
			runtimeGate.unblock()
			err := awaitWarmReady(t, done, "parent error after both readers joined")
			require.ErrorIs(t, err, want)
			require.NotErrorIs(t, err, errWarmRetainedYield)
			current := executorMapping(t, w, client.ObjectKeyFromObject(ready))
			require.Equal(t, ready.Status, current.Status)
			require.Equal(t, ready.ResourceVersion, current.ResourceVersion)
			require.Equal(t, before, executorRecord(t, w, current))
			require.Len(t, store.images, 2)
			require.Contains(t, store.leases, ready.Status.LeaseID)
		})
	}
}

// Only completed Ready revalidation can yield. An in-progress request must
// keep both final readers and its original absolute deadline when events arrive.
func TestWarmPendingReadGroupIsNotPreempted(t *testing.T) {
	publicationGate := newWarmReadyGate(t, nil, false)
	runtimeGate := newWarmReadyGate(t, nil, false)
	w, pending, _ := warmReadyChecksFixture(t, publicationGate, runtimeGate)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() { defer close(finished); done <- w.ProcessMapping(ctx, pending) }()
	defer func() { publicationGate.unblock(); runtimeGate.unblock(); cancel(); <-finished }()
	publicationCtx := awaitWarmReady(t, publicationGate.entered, "Pending publication")
	runtimeCtx := awaitWarmReady(t, runtimeGate.entered, "Pending runtime")
	next := pending.DeepCopy()
	next.Name, next.UID = "another-pending", "another-pending-uid"
	require.True(t, w.foregroundEvents().Create(event.CreateEvent{Object: next}))
	for _, readerCtx := range []context.Context{publicationCtx, runtimeCtx} {
		require.NoError(t, readerCtx.Err())
	}
	publicationGate.unblock()
	runtimeGate.unblock()
	require.NoError(t, awaitWarmReady(t, done, "Pending Ready"))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(pending))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	require.Equal(t, pending.Status.Deadline, ready.Status.Deadline)
}

func TestWarmForegroundRuntimeMutationIsNotPreempted(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	runner := w.Runtime.Importer.Runner
	w.Runtime.Importer.Runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		next := request.DeepCopy()
		next.Name, next.UID = "another-import", "another-import-uid"
		require.True(t, w.foregroundEvents().Create(event.CreateEvent{Object: next}))
		require.NoError(t, ctx.Err(), "foreground import canceled by retained scheduling")
		return runner(ctx, name, args...)
	}
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, executorMapping(t, w, client.ObjectKeyFromObject(request)).Status.Phase)
}

func TestWarmRetainedYieldDoesNotSuppressLaterCorruption(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	next := createWarmForeground(t, w, ready)
	delete(store.images, ready.Status.ImageRef)
	_, err := w.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
	require.NoError(t, err, "pending foreground should defer this full retained check")
	require.Equal(t, ready.Status, executorMapping(t, w, client.ObjectKeyFromObject(ready)).Status)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), next))
	_, err = w.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ready)})
	require.Error(t, err)
	failed := executorMapping(t, w, client.ObjectKeyFromObject(ready))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
	require.True(t, failed.Status.CleanupPending)
}
