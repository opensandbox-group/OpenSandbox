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

package wake

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	fastpathv2 "github.com/alibaba/opensandbox/ingress/pkg/fastpath/v2"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
)

type traceRecordingLifecycle struct {
	mu              sync.Mutex
	probeCount      int
	resumeTraceIDs  []string
	probeTraceIDs   []string
	resumeStartedCh chan struct{}
	allowReadyCh    chan struct{}
}

func (l *traceRecordingLifecycle) ProbeSandbox(ctx context.Context, _ sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	l.mu.Lock()
	l.probeCount++
	count := l.probeCount
	l.probeTraceIDs = append(l.probeTraceIDs, oteltrace.SpanContextFromContext(ctx).TraceID().String())
	l.mu.Unlock()

	if count == 1 {
		return sandbox.SandboxProbe{
			Phase:        sandbox.SandboxPhaseWakeable,
			RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_PAUSED,
			CheckpointID: "cp-1",
		}, nil
	}
	<-l.allowReadyCh
	return sandbox.SandboxProbe{
		Phase:          sandbox.SandboxPhaseReady,
		RuntimeState:   fastpathv2.RuntimeState_RUNTIME_STATE_READY,
		DataPlaneState: fastpathv2.DataPlaneState_DATA_PLANE_STATE_READY,
	}, nil
}

func (l *traceRecordingLifecycle) ResumeSandbox(ctx context.Context, _ sandbox.EndpointTarget, _, _ string) (sandbox.ResumeOutcome, error) {
	l.mu.Lock()
	l.resumeTraceIDs = append(l.resumeTraceIDs, oteltrace.SpanContextFromContext(ctx).TraceID().String())
	l.mu.Unlock()
	select {
	case <-l.resumeStartedCh:
	default:
		close(l.resumeStartedCh)
	}
	return sandbox.ResumeAccepted, nil
}

func TestWakeFlightInheritsTraceWhileDetachingCancellation(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
	})

	lifecycle := &traceRecordingLifecycle{
		resumeStartedCh: make(chan struct{}),
		allowReadyCh:    make(chan struct{}),
	}
	waker, err := NewWaker(Config{
		ParkBudget:        2 * time.Second,
		MaxFlightLifetime: 10 * time.Second,
		RetryInterval:     10 * time.Millisecond,
	}, lifecycle, nil, AllowAll())
	require.NoError(t, err)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	reqCtx, rootSpan := otel.Tracer("test").Start(reqCtx, "ingress.proxy")
	expectedTraceID := rootSpan.SpanContext().TraceID().String()

	target := sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "ns-wake", SandboxID: "sbx-wake", Port: 44772}
	wakeErrCh := make(chan error, 1)
	go func() {
		wakeErrCh <- waker.Wake(reqCtx, target)
	}()

	// Cancel the triggering HTTP request after ResumeSandbox runs; flight must continue to completion.
	<-lifecycle.resumeStartedCh
	cancelReq()
	require.ErrorIs(t, <-wakeErrCh, context.Canceled)
	rootSpan.End()

	close(lifecycle.allowReadyCh)
	require.Eventually(t, func() bool {
		for _, s := range exp.GetSpans() {
			if s.Name == "ingress.wake.flight" {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	require.Equal(t, []string{expectedTraceID}, lifecycle.resumeTraceIDs)
	require.GreaterOrEqual(t, len(lifecycle.probeTraceIDs), 2)
	for _, tid := range lifecycle.probeTraceIDs {
		require.Equal(t, expectedTraceID, tid)
	}

	var foundFlight bool
	for _, sp := range exp.GetSpans() {
		if sp.Name == "ingress.wake.flight" {
			foundFlight = true
			require.Equal(t, expectedTraceID, sp.SpanContext.TraceID().String())
			require.Equal(t, rootSpan.SpanContext().SpanID(), sp.Parent.SpanID())
		}
	}
	require.True(t, foundFlight)
}
