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

type traceLifecycle struct {
	mu           sync.Mutex
	probes       int
	traceIDs     []string
	resumedCh    chan struct{}
	allowReadyCh chan struct{}
}

func (l *traceLifecycle) ProbeSandbox(ctx context.Context, _ sandbox.EndpointTarget) (sandbox.SandboxProbe, error) {
	l.mu.Lock()
	l.probes++
	n := l.probes
	l.traceIDs = append(l.traceIDs, oteltrace.SpanContextFromContext(ctx).TraceID().String())
	l.mu.Unlock()
	if n == 1 {
		return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseWakeable, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_PAUSED, CheckpointID: "cp-1"}, nil
	}
	<-l.allowReadyCh
	return sandbox.SandboxProbe{Phase: sandbox.SandboxPhaseReady, RuntimeState: fastpathv2.RuntimeState_RUNTIME_STATE_READY, DataPlaneState: fastpathv2.DataPlaneState_DATA_PLANE_STATE_READY}, nil
}

func (l *traceLifecycle) ResumeSandbox(ctx context.Context, _ sandbox.EndpointTarget, _, _ string) (sandbox.ResumeOutcome, error) {
	l.mu.Lock()
	l.traceIDs = append(l.traceIDs, oteltrace.SpanContextFromContext(ctx).TraceID().String())
	l.mu.Unlock()
	close(l.resumedCh)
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

	lc := &traceLifecycle{resumedCh: make(chan struct{}), allowReadyCh: make(chan struct{})}
	waker, err := NewWaker(Config{ParkBudget: 2 * time.Second, MaxFlightLifetime: 10 * time.Second, RetryInterval: 10 * time.Millisecond}, lc, nil, AllowAll())
	require.NoError(t, err)

	reqCtx, cancel := context.WithCancel(context.Background())
	reqCtx, root := otel.Tracer("test").Start(reqCtx, "ingress.proxy")
	tid := root.SpanContext().TraceID().String()

	errCh := make(chan error, 1)
	go func() {
		errCh <- waker.Wake(reqCtx, sandbox.EndpointTarget{RouteKind: sandbox.RouteKindFastSandbox, Namespace: "ns-1", SandboxID: "sbx-1", Port: 44772})
	}()

	<-lc.resumedCh
	cancel()
	require.ErrorIs(t, <-errCh, context.Canceled)
	root.End()

	close(lc.allowReadyCh)
	require.Eventually(t, func() bool {
		for _, s := range exp.GetSpans() {
			if s.Name == "ingress.wake.flight" {
				require.Equal(t, tid, s.SpanContext.TraceID().String())
				require.Equal(t, root.SpanContext().SpanID(), s.Parent.SpanID())
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	lc.mu.Lock()
	defer lc.mu.Unlock()
	require.GreaterOrEqual(t, len(lc.traceIDs), 3)
	for _, got := range lc.traceIDs {
		require.Equal(t, tid, got)
	}
}
