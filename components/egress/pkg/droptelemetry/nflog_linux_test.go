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

//go:build linux

package droptelemetry

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/florianl/go-nflog/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
)

func setupDropMetricsCollector(t *testing.T) func() (map[string]int64, int64, string) {
	reader := sdkmetric.NewManualReader()
	provider, prior := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)), otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(prior)
		_ = telemetry.RegisterDropMetrics()
		telemetry.SetDropSampler(false, "disabled")
		_ = provider.Shutdown(context.Background())
	})
	require.NoError(t, telemetry.RegisterDropMetrics())
	return func() (map[string]int64, int64, string) {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		losses, up, cause := map[string]int64{}, int64(-1), ""
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == "egress.drop_telemetry.dropped" {
					for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
						st, _ := dp.Attributes.Value(attribute.Key("stage"))
						losses[st.AsString()] += dp.Value
					}
				} else if m.Name == "egress.drop_telemetry.sampler_up" {
					if pts := m.Data.(metricdata.Gauge[int64]).DataPoints; len(pts) > 0 {
						c, _ := pts[0].Attributes.Value(attribute.Key("cause"))
						up, cause = pts[0].Value, c.AsString()
					}
				}
			}
		}
		return losses, up, cause
	}
}
func TestDispatchAndRuntimeLossAccounting(t *testing.T) {
	valid := []byte{0x45, 0, 0, 40, 0, 0, 0, 0, 0, 6, 0, 0, 10, 0, 0, 5, 192, 0, 2, 1, 0xd4, 0x31, 0x01, 0xbb, 0, 0, 0, 0, 0, 0, 0, 0, 5 << 4, 0, 0, 0, 0, 0, 0, 0}
	icmp := append([]byte(nil), valid...)
	icmp[9] = 1
	var packets, gotPackets []Packet
	var errs []error
	var emitPacket func(Packet)
	var emitErr, fallbackErr func(error)
	onP, onE := func(p Packet) { packets = append(packets, p) }, func(e error) { errs = append(errs, e) }
	for _, attr := range []nflog.Attribute{{Payload: &valid}, {Prefix: new("other:prefix"), Payload: new(valid[:10])}, {Prefix: new("other:prefix")}, {Prefix: new("osb:unknown_reason"), Payload: &valid}} {
		dispatchNFLOGAttribute(attr, onP, onE)
	}
	require.True(t, len(packets) == 0 && len(errs) == 0)
	for _, attr := range []nflog.Attribute{{Prefix: new("osb:deny_set")}, {Prefix: new("osb:deny_set"), Payload: new(valid[:10])}, {Prefix: new("osb:default_deny"), Payload: &icmp}} {
		dispatchNFLOGAttribute(attr, onP, onE)
	}
	require.True(t, len(packets) == 0 && len(errs) == 3 && errors.Is(errs[0], errDecodePacket) && errors.Is(errs[1], errDecodePacket) && errors.Is(errs[2], errDecodePacket))
	dispatchNFLOGAttribute(nflog.Attribute{Prefix: new("osb:deny_set\x00"), Payload: &valid}, onP, onE)
	require.True(t, len(packets) == 1 && packets[0] == Packet{SrcIP: netip.MustParseAddr("10.0.0.5"), DstIP: netip.MustParseAddr("192.0.2.1"), SrcPort: 54321, DstPort: 443, Proto: "tcp", Reason: DenySet})
	collect, ctx, cfg := setupDropMetricsCollector(t), t.Context(), DefaultConfig()
	cfg.Mode, cfg.Poll = Sample, time.Hour
	rt := New(cfg, "unused")
	stop := rt.Start(ctx, func(context.Context, string) ([]byte, error) { return nil, nil }, func(_ context.Context, _ Config, onP func(Packet), onE func(error)) (func(), error) {
		emitPacket, emitErr = onP, onE
		onE(syscall.ENOBUFS)
		onE(errDecodePacket)
		return func() {}, nil
	}, func(p Packet) { gotPackets = append(gotPackets, p) })
	t.Cleanup(stop)
	losses, up, cause := collect()
	require.True(t, New(Config{}, "unused").Mode() == Off && rt.SamplingStarted() && rt.SamplingActive() && len(losses) == 0 && up == 1)
	for _, attr := range []nflog.Attribute{{Prefix: new("osb:deny_set")}, {Prefix: new("osb:deny_set"), Payload: new(valid[:10])}, {Prefix: new("other:prefix")}} {
		dispatchNFLOGAttribute(attr, emitPacket, emitErr)
	}
	losses, up, _ = collect()
	require.True(t, up == 1 && len(losses) == 1 && losses["decode"] == 2)
	emitErr(fmt.Errorf("netlink receive: %w", syscall.ENOBUFS))
	losses, up, cause = collect()
	require.True(t, up == 0 && cause == "receive" && losses["decode"] == 2 && losses["nflog_overrun"] == 1)
	dispatchNFLOGAttribute(nflog.Attribute{Prefix: new("osb:deny_set"), Payload: &valid}, emitPacket, emitErr)
	_, up, cause = collect()
	require.True(t, len(gotPackets) == 1 && up == 1 && cause == "")
	stop()
	emitErr(syscall.ENOBUFS)
	emitErr(errDecodePacket)
	rtFB := New(cfg, "unused")
	t.Cleanup(rtFB.Start(ctx, func(context.Context, string) ([]byte, error) { return nil, errors.New("probe rejected") }, func(_ context.Context, _ Config, _ func(Packet), onE func(error)) (func(), error) {
		fallbackErr = onE
		return func() {}, nil
	}, func(Packet) {}))
	fallbackErr(syscall.ENOBUFS)
	fallbackErr(errDecodePacket)
	losses, _, _ = collect()
	require.True(t, rt.SamplingStarted() && !rt.SamplingActive() && rtFB.Mode() == Counter && !rtFB.SamplingStarted() && !rtFB.SamplingActive() && len(losses) == 2 && losses["decode"] == 2 && losses["nflog_overrun"] == 1)
}

type blockingWarnLogger struct {
	slogger.Logger
	started, release chan struct{}
	startedOnce      sync.Once
	mu               sync.Mutex
	msgs             []string
}

func (l *blockingWarnLogger) Warnf(format string, args ...any) {
	l.mu.Lock()
	l.msgs = append(l.msgs, fmt.Sprintf(format, args...))
	l.mu.Unlock()
	l.startedOnce.Do(func() { close(l.started) })
	<-l.release
}
func waitCh(t *testing.T, ch <-chan struct{}, label string) {
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("%s timed out", label)
	}
}
func runWithin(t *testing.T, label string, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	waitCh(t, done, label)
}
func TestPollFailureAndErrorAdmissionIsolation(t *testing.T) {
	collect, priorLog := setupDropMetricsCollector(t), log.Logger
	t.Cleanup(func() { log.Logger = priorLog })
	newBlocked := func() (*blockingWarnLogger, func()) {
		b := &blockingWarnLogger{Logger: priorLog, started: make(chan struct{}), release: make(chan struct{})}
		unblock := sync.OnceFunc(func() { close(b.release) })
		log.Logger = b
		t.Cleanup(unblock)
		return b, unblock
	}
	blocked, unblock := newBlocked()
	ctx, cfg := t.Context(), DefaultConfig()
	cfg.Mode, cfg.Poll = Sample, time.Hour
	rt, okRun, failRead := New(cfg, "unused"), func(context.Context, string) ([]byte, error) { return nil, nil }, func(context.Context) (map[string]uint64, error) { return nil, errors.New("read failed") }
	rt.read = failRead
	var emitPacket func(Packet)
	var emitErr func(error)
	var gotPackets atomic.Int64
	var finishRepl func()
	stop := rt.Start(ctx, okRun, func(_ context.Context, _ Config, onP func(Packet), onE func(error)) (func(), error) {
		emitPacket, emitErr = onP, onE
		return func() {}, nil
	}, func(Packet) { gotPackets.Add(1) })
	t.Cleanup(stop)
	t.Cleanup(unblock)
	runWithin(t, "Poll", func() { rt.Poll(ctx) })
	waitCh(t, blocked.started, "warn worker blocked")
	runWithin(t, "BeginReplacement/emit", func() {
		_, finishRepl = rt.BeginReplacement(ctx)
		emitErr(syscall.ENOBUFS)
		emitPacket(Packet{Reason: DenySet})
	})
	defer finishRepl()
	losses, _, _ := collect()
	require.True(t, gotPackets.Load() == 1 && losses["nflog_overrun"] == 1 && len(losses) == 1)
	runWithin(t, "stop", stop)
	queuedBefore := len(rt.warnCh)
	rt.warnf("dropped after stop")
	queuedAfter := len(rt.warnCh)
	emitErr(syscall.ENOBUFS)
	emitErr(errDecodePacket)
	losses, _, _ = collect()
	unblock()
	waitCh(t, rt.warnDone, "warn worker exit")
	blocked.mu.Lock()
	require.True(t, queuedBefore > 0 && queuedAfter == queuedBefore && len(losses) == 1 && losses["nflog_overrun"] == 1 && len(blocked.msgs) == 1)
	blocked.mu.Unlock()
	blocked2, unblock2 := newBlocked()
	for _, tc := range []struct {
		mode            Mode
		bindErr, runErr error
	}{{Counter, nil, nil}, {Sample, errors.New("bind fail"), nil}, {Sample, nil, errors.New("probe fail")}} {
		cfg.Mode = tc.mode
		r2 := New(cfg, "unused")
		r2.read = failRead
		runWithin(t, "fallback", func() {
			t.Cleanup(r2.Start(ctx, func(context.Context, string) ([]byte, error) { return nil, tc.runErr }, func(context.Context, Config, func(Packet), func(error)) (func(), error) { return func() {}, tc.bindErr }, func(Packet) {}))
			t.Cleanup(unblock2)
			_, f := r2.BeginReplacement(ctx)
			f()
			r2.Poll(ctx)
		})
		require.True(t, r2.Mode() == Counter && !r2.SamplingStarted() && !r2.SamplingActive())
	}
	unblock2()
	cfg.Mode = Sample
	rtPoll, polledOnce, skipped := New(Config{Mode: Counter, Poll: 2 * time.Millisecond}, "unused"), make(chan struct{}), make(chan struct{})
	sigPolled := sync.OnceFunc(func() { close(polledOnce) })
	rtPoll.onTryPollSkip, rtPoll.read = sync.OnceFunc(func() { close(skipped) }), func(context.Context) (map[string]uint64, error) { sigPolled(); return map[string]uint64{}, nil }
	stopPoll := rtPoll.Start(ctx, nil, nil, func(Packet) {})
	t.Cleanup(stopPoll)
	waitCh(t, polledOnce, "poller tick")
	_, finishPollRepl := rtPoll.BeginReplacement(ctx)
	defer finishPollRepl()
	waitCh(t, skipped, "poller skip")
	runWithin(t, "stopPoll", stopPoll)
	waitCh(t, rtPoll.pollerDone, "poller exit")
	rtTerm := New(cfg, "unused")
	t.Cleanup(rtTerm.Start(ctx, okRun, func(_ context.Context, _ Config, _ func(Packet), onError func(error)) (func(), error) {
		onError(terminalReceiveError{err: errors.New("socket closed during probe")})
		return func() {}, nil
	}, func(Packet) {}))
	_, up, cause := collect()
	require.True(t, rtTerm.Mode() == Sample && !rtTerm.SamplingStarted() && !rtTerm.SamplingActive() && up == 0 && cause == "receive")
	require.Eventually(t, func() bool {
		blocked2.mu.Lock()
		defer blocked2.mu.Unlock()
		return strings.Contains(strings.Join(blocked2.msgs, "\n"), "socket closed during probe")
	}, time.Second, 5*time.Millisecond)
}
