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
	"sync"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	content "github.com/containerd/containerd/api/services/content/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Block the first content read at the client boundary, where Verify must join
// its own work before returning. Server-side RPC cancellation alone would not
// prove that the executor waited for the local reader to exit.
type warmReadyContentClient struct {
	content.ContentClient
	before func(context.Context) error
	once   sync.Once
}

func (c *warmReadyContentClient) Read(ctx context.Context, request *content.ReadContentRequest, opts ...grpc.CallOption) (content.Content_ReadClient, error) {
	var err error
	c.once.Do(func() { err = c.before(ctx) })
	if err != nil {
		return nil, err
	}
	return c.ContentClient.Read(ctx, request, opts...)
}

type warmReadyGate struct {
	entered  chan context.Context
	release  chan struct{}
	canceled chan struct{}
	exited   chan struct{}
	once     sync.Once
	err      error
	join     bool
}

func newWarmReadyGate(t *testing.T, cause error, join bool) *warmReadyGate {
	t.Helper()
	g := &warmReadyGate{entered: make(chan context.Context, 1), release: make(chan struct{}), canceled: make(chan struct{}), exited: make(chan struct{}), err: cause, join: join}
	t.Cleanup(g.unblock)
	return g
}

func (g *warmReadyGate) unblock() { g.once.Do(func() { close(g.release) }) }

func (g *warmReadyGate) run(ctx context.Context) error {
	defer close(g.exited)
	g.entered <- ctx
	select {
	case <-ctx.Done():
		close(g.canceled)
		if g.join {
			<-g.release
		}
		return ctx.Err()
	case <-g.release:
		return g.err
	}
}

func awaitWarmReady[T any](t *testing.T, ch <-chan T, description string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}

// A durable, completed Prepare with a Pending mapping is a normal recovery
// boundary. Seed it with the complete executor, then independently hold both
// read-only Ready gates without repeating runtime mutations.
func warmReadyChecksFixture(t *testing.T, publicationGate, runtimeGate *warmReadyGate) (*WarmAgent, *sandboxv1alpha1.WarmMapping, *warmRuntimeStore) {
	t.Helper()
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	current.Status.Phase = sandboxv1alpha1.WarmMappingPhasePending
	current.Status.ImageRef, current.Status.LeaseID = "", ""
	current.Status.SizeBytes, current.Status.CompletionTime = 0, nil
	require.NoError(t, w.Checkpoint.Client.Status().Update(context.Background(), current))
	measure := w.MeasureRuntime
	w.MeasureRuntime = func(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
		if err := publicationGate.run(ctx); err != nil {
			return WarmRuntimeMeasurement{}, err
		}
		return measure(ctx, class)
	}
	w.Runtime.Content = &warmReadyContentClient{ContentClient: w.Runtime.Content, before: runtimeGate.run}
	return w, current, store
}

func TestWarmExecutorReadyChecksOverlap(t *testing.T) {
	for _, first := range []string{"publication", "runtime"} {
		t.Run(first+"-finishes-first", func(t *testing.T) {
			publicationGate := newWarmReadyGate(t, nil, false)
			runtimeGate := newWarmReadyGate(t, nil, false)
			w, request, _ := warmReadyChecksFixture(t, publicationGate, runtimeGate)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() { defer close(finished); done <- w.ProcessMapping(ctx, request) }()
			defer func() { publicationGate.unblock(); runtimeGate.unblock(); cancel(); <-finished }()
			publicationCtx := awaitWarmReady(t, publicationGate.entered, "publication gate")
			runtimeCtx := awaitWarmReady(t, runtimeGate.entered, "runtime gate while publication is blocked")
			for _, gateCtx := range []context.Context{publicationCtx, runtimeCtx} {
				deadline, ok := gateCtx.Deadline()
				require.True(t, ok)
				require.True(t, request.CreationTimestamp.Add(warmTimeout).Equal(deadline), "Ready verification extended the original deadline")
			}
			gate := publicationGate
			if first == "runtime" {
				gate = runtimeGate
			}
			gate.unblock()
			awaitWarmReady(t, gate.exited, "first reader exit")
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhasePending, current.Status.Phase)
			require.Nil(t, current.Status.CompletionTime)
			select {
			case err := <-done:
				t.Fatalf("executor returned before both readers completed: %v", err)
			default:
			}
			publicationGate.unblock()
			runtimeGate.unblock()
			err := awaitWarmReady(t, done, "Ready result")
			require.NoError(t, err)
			ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
			require.Equal(t, request.Status.Deadline, ready.Status.Deadline)
		})
	}
}

func TestWarmExecutorReadyChecksCancelAndJoin(t *testing.T) {
	for _, mode := range []string{"publication-fails", "runtime-fails", "parent-canceled", "parent-deadline"} {
		t.Run(mode, func(t *testing.T) {
			cause := errors.New("injected read-only verification failure")
			publicationGate := newWarmReadyGate(t, cause, true)
			runtimeGate := newWarmReadyGate(t, cause, true)
			w, request, store := warmReadyChecksFixture(t, publicationGate, runtimeGate)
			ctx, cancel := context.WithCancel(context.Background())
			if mode == "parent-deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			}
			defer cancel()
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() { defer close(finished); done <- w.ProcessMapping(ctx, request) }()
			defer func() { publicationGate.unblock(); runtimeGate.unblock(); cancel(); <-finished }()
			publicationCtx := awaitWarmReady(t, publicationGate.entered, "publication gate")
			runtimeCtx := awaitWarmReady(t, runtimeGate.entered, "runtime gate")
			peer := runtimeGate
			switch mode {
			case "publication-fails":
				publicationGate.unblock()
			case "runtime-fails":
				runtimeGate.unblock()
				peer = publicationGate
			case "parent-canceled":
				cancel()
			case "parent-deadline":
				parentDeadline, _ := ctx.Deadline()
				for _, gateCtx := range []context.Context{publicationCtx, runtimeCtx} {
					deadline, _ := gateCtx.Deadline()
					require.Equal(t, parentDeadline, deadline)
				}
			}
			awaitWarmReady(t, peer.canceled, "sibling cancellation")
			if mode == "parent-canceled" || mode == "parent-deadline" {
				awaitWarmReady(t, publicationGate.canceled, "publication cancellation")
			}
			select {
			case err := <-done:
				t.Fatalf("executor returned before canceled reader exited: %v", err)
			default:
			}
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhasePending, current.Status.Phase, "failure status must wait for reader exit")
			record := executorRecord(t, w, current)
			require.True(t, record.MutationsFinished)
			require.False(t, record.CleanupStarted)
			publicationGate.unblock()
			runtimeGate.unblock()
			err := awaitWarmReady(t, done, "failed verification result")
			if mode == "parent-canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else if mode == "parent-deadline" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.ErrorIs(t, err, cause)
			}
			current = executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.NotEqual(t, sandboxv1alpha1.WarmMappingPhaseReady, current.Status.Phase)
			require.Nil(t, current.Status.CompletionTime)
			store.mu.Lock()
			imageCount := len(store.images)
			store.mu.Unlock()
			require.Equal(t, 2, imageCount, "read-only failure removed ownership evidence")
		})
	}
}
