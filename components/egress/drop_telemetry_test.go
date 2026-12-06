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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
)

type dropAuditCapture struct {
	slogger.Logger
	fields map[string]any
	events int
}

func (l *dropAuditCapture) With(fields ...slogger.Field) slogger.Logger {
	for _, f := range fields {
		l.fields[f.Key] = f.Value
	}
	return l
}
func (l *dropAuditCapture) Infof(string, ...any) { l.events++ }
func TestDropAuditSubjectResolution(t *testing.T) {
	capture := &dropAuditCapture{Logger: log.Logger, fields: map[string]any{}}
	setTestEgressLoggers(t, capture, nil)
	t.Setenv(constants.EnvSandboxID, "process-id")
	src := netip.MustParseAddr("10.0.0.5")
	p := droptelemetry.Packet{SrcIP: src, SrcPort: 51234, DstIP: netip.MustParseAddr("192.0.2.1"), DstPort: 443, Proto: "tcp", Reason: droptelemetry.DenySet}
	reg := subject.NewRegistry(nil, nil)
	reg.EnableSourceIPAuditIndex()
	reg.Register(subject.FromSandboxUID("guest-uid"), subject.SubjectKey{SourceIP: src}, subject.Fencing{})
	auditBlockedPacket(p, subjectDropResolver(reg))
	require.Equal(t, 1, capture.events)
	_, err := time.Parse(time.RFC3339Nano, capture.fields["observed_at"].(string))
	require.True(t, err == nil && capture.fields["opensandbox.event"] == "egress.blocked_ip" && capture.fields["sandbox_id"] == "guest-uid" &&
		capture.fields["subject_id"] == "s-guest-uid" && capture.fields["src_port"] == uint16(51234) && capture.fields["dst_ip"] == "192.0.2.1")
	capture.fields = map[string]any{}
	p.SrcIP = netip.MustParseAddr("10.0.0.6")
	auditBlockedPacket(p, subjectDropResolver(reg))
	require.True(t, capture.fields["sandbox_id"] == "" && capture.fields["subject_id"] == nil)
	capture.fields = map[string]any{}
	auditBlockedPacket(p, nil)
	require.True(t, capture.fields["sandbox_id"] == "process-id" && capture.fields["subject_id"] == nil)
}

func TestDropReceiveErrorGauge(t *testing.T) {
	export := captureTransitions(t)
	t.Cleanup(func() { telemetry.SetDropSampler(false, "disabled") })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := droptelemetry.DefaultConfig()
	cfg.Mode = droptelemetry.Sample
	cfg.Poll = time.Hour
	rt := droptelemetry.New(cfg, "unused")
	var receiveError func(error)
	stop := rt.Start(ctx, func(context.Context, string) ([]byte, error) { return nil, nil }, func(_ context.Context, _ droptelemetry.Config, _ func(droptelemetry.Packet), failure func(error)) (func(), error) {
		receiveError = failure
		return func() {}, nil
	}, func(droptelemetry.Packet) {})
	defer stop()
	require.NotNil(t, receiveError)
	receiveError(errors.New("injected receive failure"))
	flushCtx, flushCancel := context.WithTimeout(ctx, 5*time.Second)
	defer flushCancel()
	require.NoError(t, telemetry.ForceFlush(flushCtx))
	var body []byte
	select {
	case body = <-export.received:
	case <-flushCtx.Done():
		t.Fatal("sampler gauge was not exported")
	}
	var request collectormetrics.ExportMetricsServiceRequest
	require.NoError(t, proto.Unmarshal(body, &request))
	found := false
	for _, resource := range request.ResourceMetrics {
		for _, scope := range resource.ScopeMetrics {
			for _, m := range scope.Metrics {
				if m.Name != "egress.drop_telemetry.sampler_up" {
					continue
				}
				points := m.GetGauge().DataPoints
				require.Len(t, points, 1)
				require.EqualValues(t, 0, points[0].GetAsInt())
				require.Len(t, points[0].Attributes, 1)
				require.Equal(t, "cause", points[0].Attributes[0].Key)
				require.Equal(t, "receive", points[0].Attributes[0].Value.GetStringValue())
				found = true
			}
		}
	}
	require.True(t, found)
}

func TestStartDropTelemetry(t *testing.T) {
	t.Setenv(droptelemetry.EnvMode, "off")
	t.Setenv(droptelemetry.EnvRate, "invalid")
	rt, stop, err := startDropTelemetry(context.Background(), "unused", nil, nil)
	require.NoError(t, err)
	require.Nil(t, rt)
	stop()
	t.Setenv(droptelemetry.EnvMode, "invalid")
	_, _, err = startDropTelemetry(context.Background(), "unused", nil, nil)
	require.Error(t, err)
	t.Setenv(droptelemetry.EnvMode, "sample")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bound, audited, closed := false, false, false
	var emitSample func(droptelemetry.Packet)
	packet := droptelemetry.Packet{Reason: droptelemetry.DenySet}
	rt, stop, err = startDropTelemetryWith(ctx, "unused", func(context.Context, string) ([]byte, error) { return nil, nil }, func(_ context.Context, _ droptelemetry.Config, emit func(droptelemetry.Packet), _ func(error)) (func(), error) {
		bound = true
		emitSample = emit
		emit(packet)
		return func() { closed = true }, nil
	}, func(got droptelemetry.Packet) { audited = true; require.Equal(t, packet, got) })
	require.NoError(t, err)
	require.NotNil(t, rt)
	require.True(t, bound)
	require.False(t, audited, "callbacks before a verified probe are discarded")
	emitSample(packet)
	require.True(t, audited)
	stop()
	require.True(t, closed)
}

type blockingAuditLogger struct {
	slogger.Logger
	firstWriteStarted, release chan struct{}
	startedOnce                *sync.Once
	auditWrites                *atomic.Int64
	forward                    bool
}

func newBlockingAuditLogger(base slogger.Logger, forward bool) (*blockingAuditLogger, func()) {
	b := &blockingAuditLogger{Logger: base, firstWriteStarted: make(chan struct{}), release: make(chan struct{}), startedOnce: &sync.Once{}, auditWrites: &atomic.Int64{}, forward: forward}
	return b, sync.OnceFunc(func() { close(b.release) })
}
func (l *blockingAuditLogger) With(fields ...slogger.Field) slogger.Logger {
	if !l.forward {
		return l
	}
	c := *l
	c.Logger = l.Logger.With(fields...)
	return &c
}
func (l *blockingAuditLogger) Infof(format string, args ...any) {
	l.startedOnce.Do(func() { close(l.firstWriteStarted) })
	<-l.release
	if l.forward {
		l.Logger.Infof(format, args...)
	}
	l.auditWrites.Add(1)
}
func (l *blockingAuditLogger) Warnf(string, ...any) { <-l.release }
func newDropMetricCollector(t *testing.T) func(telemetry.DropLossStage) int64 {
	_ = telemetry.EgressLogFields()
	reader := sdkmetric.NewManualReader()
	provider, priorMP := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)), otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(priorMP)
		_ = telemetry.RegisterDropMetrics()
		telemetry.SetDropSampler(false, "disabled")
		_ = provider.Shutdown(context.Background())
	})
	require.NoError(t, telemetry.RegisterDropMetrics())
	return func(stage telemetry.DropLossStage) int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		name, total := "egress.blocked.samples", int64(0)
		if stage != "" {
			name = "egress.drop_telemetry.dropped"
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == name {
					for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
						if v, ok := dp.Attributes.Value(attribute.Key("stage")); stage == "" || (ok && v.AsString() == string(stage)) {
							total += dp.Value
						}
					}
				}
			}
		}
		return total
	}
}
func sampleBlockedPacket(srcIP string, srcPort, dstPort uint16) droptelemetry.Packet {
	return droptelemetry.Packet{SrcIP: netip.MustParseAddr(srcIP), SrcPort: srcPort, DstIP: netip.MustParseAddr("192.0.2.52"), DstPort: dstPort, Proto: "udp", Reason: droptelemetry.DefaultDeny}
}
func parseTopLevelJSONKeys(t *testing.T, line string) map[string][]any {
	dec, out := json.NewDecoder(strings.NewReader(line)), map[string][]any{}
	tok, err := dec.Token()
	require.True(t, err == nil && tok == json.Delim('{'))
	for dec.More() {
		kTok, kErr := dec.Token()
		var val any
		require.True(t, kErr == nil && dec.Decode(&val) == nil)
		out[kTok.(string)] = append(out[kTok.(string)], val)
	}
	return out
}
func readAuditLines(t *testing.T, path string) []string {
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.FieldsFunc(strings.TrimSpace(string(raw)), func(r rune) bool { return r == '\n' })
}
func waitWithin(t *testing.T, ch <-chan struct{}, timeout time.Duration, label string) {
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("%s timed out after %v", label, timeout)
	}
}
func mustCompleteWithin(t *testing.T, timeout time.Duration, label string, fn func()) {
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	waitWithin(t, done, timeout, label)
}
func startMockSampleDropTelemetry(t *testing.T, ctx context.Context, resolve func(netip.Addr) (string, bool), queueSize int, closeTimeout time.Duration, observers ...func(droptelemetry.Packet)) (rt *droptelemetry.Runtime, emit func(droptelemetry.Packet), emitErr func(error), stop func(), writerExited <-chan struct{}) {
	t.Helper()
	t.Setenv(droptelemetry.EnvMode, "sample")
	var err error
	rt, stop, writerExited, err = startDropTelemetryWithAudit(ctx, "unused", func(context.Context, string) ([]byte, error) { return nil, nil }, func(_ context.Context, _ droptelemetry.Config, onP func(droptelemetry.Packet), onE func(error)) (func(), error) {
		emit, emitErr = onP, onE
		return func() {}, nil
	}, resolve, queueSize, closeTimeout, observers...)
	require.True(t, err == nil && emit != nil && emitErr != nil)
	t.Cleanup(stop)
	return rt, emit, emitErr, stop, writerExited
}
func setTestEgressLoggers(t *testing.T, ordinary, auditBase slogger.Logger) {
	priorLog, priorAudit := log.Logger, dropAuditBaseLogger
	log.Logger, dropAuditBaseLogger = ordinary, auditBase
	t.Cleanup(func() { log.Logger, dropAuditBaseLogger = priorLog, priorAudit })
}
func useTestLog(t *testing.T, level, outPath string, extra ...slogger.Field) slogger.Logger {
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	dn, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dn.Close() })
	priorOut, priorErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, dn
	defer func() { os.Stdout, os.Stderr = priorOut, priorErr }()
	cfg := slogger.Config{Level: level, OutputPaths: []string{"stdout"}, ErrorOutputPaths: []string{"stderr"}}
	var ordinary, auditBase slogger.Logger
	if len(extra) > 0 {
		ordinary, auditBase = newEgressLoggers(cfg, extra)
	} else if ordinary, err = slogger.New(cfg); err != nil {
		t.Fatal(err)
	}
	setTestEgressLoggers(t, ordinary, auditBase)
	return ordinary
}

func TestDropAuditDelivery(t *testing.T) {
	t.Run("unsampled_burst", func(t *testing.T) {
		count, outPath := newDropMetricCollector(t), filepath.Join(t.TempDir(), "blocked.jsonl")
		useTestLog(t, "info", outPath)
		t.Setenv(constants.EnvSandboxID, "sbx-burst")
		rt, emit, _, stop, _ := startMockSampleDropTelemetry(t, t.Context(), nil, dropAuditQueueSize, dropAuditCloseTimeout)
		active := dropAuditActive(rt)
		for i := range 201 {
			emit(sampleBlockedPacket("10.0.0.5", uint16(40000+i), uint16(1000+i)))
		}
		stop()
		_ = log.Logger.Sync()
		lines := readAuditLines(t, outPath)
		keys := parseTopLevelJSONKeys(t, lines[0])
		_, err := time.Parse(time.RFC3339Nano, keys["observed_at"][0].(string))
		require.True(t, active && !dropAuditActive(rt) && count("") == 201 && len(lines) == 201 && err == nil && keys["opensandbox.event"][0] == "egress.blocked_ip" && keys["src_port"][0] == float64(40000))
	})
	t.Run("single_audit_keys_with_conflicting_extra_attrs", func(t *testing.T) {
		_ = newDropMetricCollector(t)
		outPath := filepath.Join(t.TempDir(), "egress-loggers.jsonl")
		useTestLog(t, "info", outPath,
			slogger.Field{Key: "level", Value: "fatal"}, slogger.Field{Key: "ts", Value: "1970-01-01"}, slogger.Field{Key: "logger", Value: "spoofed.logger"}, slogger.Field{Key: "msg", Value: "spoofed msg"}, slogger.Field{Key: "observed_at", Value: "1970-01-01T00:00:00Z"}, slogger.Field{Key: "sandbox_id", Value: "process-id"}, slogger.Field{Key: "subject_id", Value: "spoofed-subject"},
			slogger.Field{Key: "opensandbox.event", Value: "spoofed.event"}, slogger.Field{Key: "src_ip", Value: "1.2.3.4"}, slogger.Field{Key: "src_port", Value: "9999"}, slogger.Field{Key: "dst_ip", Value: "5.6.7.8"}, slogger.Field{Key: "dst_port", Value: "80"}, slogger.Field{Key: "proto", Value: "icmp"}, slogger.Field{Key: "reason", Value: "spoofed_reason"}, slogger.Field{Key: "pool", Value: "alpha"},
		)
		t.Setenv(constants.EnvSandboxID, "process-id")
		log.Infof("ordinary diagnostic")
		reg := subject.NewRegistry(nil, nil)
		reg.EnableSourceIPAuditIndex()
		reg.Register(subject.FromSandboxUID("guest-uid"), subject.SubjectKey{SourceIP: netip.MustParseAddr("10.0.0.5")}, subject.Fencing{})
		_, emitSidecar, _, stopSidecar, _ := startMockSampleDropTelemetry(t, t.Context(), nil, dropAuditQueueSize, dropAuditCloseTimeout)
		emitSidecar(sampleBlockedPacket("10.0.0.5", 50001, 443))
		stopSidecar()
		_, emitFSB, _, stopFSB, _ := startMockSampleDropTelemetry(t, t.Context(), subjectDropResolver(reg), dropAuditQueueSize, dropAuditCloseTimeout)
		emitFSB(sampleBlockedPacket("10.0.0.5", 50002, 443))
		emitFSB(sampleBlockedPacket("10.0.0.6", 50003, 443))
		stopFSB()
		_ = log.Logger.Sync()
		lines := readAuditLines(t, outPath)
		require.True(t, len(lines) == 4 && len(parseTopLevelJSONKeys(t, lines[0])["sandbox_id"]) == 1 && parseTopLevelJSONKeys(t, lines[0])["sandbox_id"][0] == "process-id")
		for i, want := range []struct {
			sbx, sub, ip string
			port         float64
		}{{"process-id", "", "10.0.0.5", 50001}, {"guest-uid", "s-guest-uid", "10.0.0.5", 50002}, {"", "", "10.0.0.6", 50003}} {
			keys := parseTopLevelJSONKeys(t, lines[i+1])
			for k, v := range map[string]any{"level": "info", "msg": "egress blocked IP", "opensandbox.event": "egress.blocked_ip", "sandbox_id": want.sbx, "src_ip": want.ip, "src_port": want.port, "dst_ip": "192.0.2.52", "dst_port": float64(443), "proto": "udp", "reason": "default_deny", "pool": "alpha", "logger": "opensandbox.egress"} {
				require.Equal(t, []any{v}, keys[k], "line %d key %q", i+1, k)
			}
			_, err := time.Parse(time.RFC3339Nano, keys["observed_at"][0].(string))
			require.True(t, err == nil && len(keys["ts"]) == 1 && keys["ts"][0] != "1970-01-01" && len(keys["observed_at"]) == 1 && keys["observed_at"][0] != "1970-01-01T00:00:00Z" &&
				((want.sub == "" && len(keys["subject_id"]) == 0) || (len(keys["subject_id"]) == 1 && keys["subject_id"][0] == want.sub)))
		}
	})
	t.Run("blocked_shared_sink_overrun_and_stop_timeout", func(t *testing.T) {
		count := newDropMetricCollector(t)
		blocked, unblock := newBlockingAuditLogger(log.Logger, false)
		setTestEgressLoggers(t, blocked, blocked)
		reg := subject.NewRegistry(nil, nil)
		reg.EnableSourceIPAuditIndex()
		var observed, resolveCalls atomic.Int64
		resolve := func(ip netip.Addr) (string, bool) { resolveCalls.Add(1); return subjectDropResolver(reg)(ip) }
		_, emit, emitErr, stop, writerExited := startMockSampleDropTelemetry(t, t.Context(), resolve, 2, 50*time.Millisecond, func(droptelemetry.Packet) { observed.Add(1) })
		enforceEntered, enforceDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(enforceDone)
			_, _ = reg.RegisterAndEnforce(subject.FromSandboxUID("guest-uid"), subject.SubjectKey{SourceIP: netip.MustParseAddr("10.0.0.5")}, subject.Fencing{}, func() error {
				close(enforceEntered)
				log.Warnf("enforce blocked on shared sink")
				return nil
			}, nil)
		}()
		t.Cleanup(func() { <-enforceDone })
		t.Cleanup(unblock)
		waitWithin(t, enforceEntered, 2*time.Second, "enforce lock")
		mustCompleteWithin(t, time.Second, "first emit", func() { emit(sampleBlockedPacket("10.0.0.5", 41000, 443)) })
		waitWithin(t, blocked.firstWriteStarted, 2*time.Second, "first write")
		mustCompleteWithin(t, time.Second, "ENOBUFS + 9 emits", func() {
			emitErr(syscall.ENOBUFS)
			for i := 1; i < 10; i++ {
				emit(sampleBlockedPacket("10.0.0.5", uint16(41000+i), uint16(1000+i)))
			}
		})
		require.True(t, (runtime.GOOS != "linux" || count(telemetry.DropLossNFLOGOverrun) == 1) && observed.Load() == 10 && resolveCalls.Load() == 3 && count(telemetry.DropLossQueueFull) == 7)
		mustCompleteWithin(t, 500*time.Millisecond, "stop", stop)
		require.EqualValues(t, 9, count(telemetry.DropLossQueueFull))
		unblock()
		waitWithin(t, writerExited, 2*time.Second, "writer exit")
		waitWithin(t, enforceDone, 2*time.Second, "enforce exit")
		require.True(t, blocked.auditWrites.Load() == 1 && count(telemetry.DropLossQueueFull) == 9)
		blocked2, unblock2 := newBlockingAuditLogger(log.Logger, false)
		w, stopDone := newDropAuditWriter(blocked2, "", 4, time.Hour), make(chan struct{})
		w.start()
		t.Cleanup(w.stop)
		t.Cleanup(unblock2)
		for range 3 {
			w.enqueue(sampleBlockedPacket("10.0.0.5", 40000, 443), nil)
		}
		waitWithin(t, blocked2.firstWriteStarted, 2*time.Second, "deadline first write")
		go func() {
			defer close(stopDone)
			w.stop()
		}()
		t.Cleanup(func() { <-stopDone })
		t.Cleanup(unblock2)
		require.Eventually(t, func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.closed {
				w.deadline = time.Now().Add(-time.Millisecond)
			}
			return w.closed
		}, time.Second, time.Millisecond)
		unblock2()
		waitWithin(t, w.exited, 2*time.Second, "deadline writer exit")
		waitWithin(t, stopDone, 2*time.Second, "deadline stop exit")
		require.True(t, blocked2.auditWrites.Load() == 1 && count(telemetry.DropLossQueueFull) == 11)
	})
	t.Run("parent_cancel_drain_and_delayed_writer_observed_at", func(t *testing.T) {
		count, dir := newDropMetricCollector(t), t.TempDir()
		outPath, delayedPath := filepath.Join(dir, "cancel-drain.jsonl"), filepath.Join(dir, "delayed-ts.jsonl")
		useTestLog(t, "info", outPath)
		t.Setenv(constants.EnvSandboxID, "sbx-cancel")
		t.Setenv(droptelemetry.EnvMode, "sample")
		ctx, cancel := context.WithCancel(context.Background())
		enteredObs, releaseObs, closeNF, emitDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		release, stop := sync.OnceFunc(func() { close(releaseObs) }), func() {}
		var emit func(droptelemetry.Packet)
		t.Cleanup(func() {
			beforeStartAuditWriter = nil
			release()
			stop()
			cancel()
		})
		beforeStartAuditWriter = func(rt *droptelemetry.Runtime) {
			go func() {
				defer close(emitDone)
				emit(sampleBlockedPacket("10.0.0.5", 51111, 443))
			}()
			t.Cleanup(func() { <-emitDone })
			t.Cleanup(release)
			waitWithin(t, enteredObs, 2*time.Second, "observer entry")
			cancel()
			require.Eventually(t, func() bool { return !rt.SamplingActive() }, time.Second, time.Millisecond)
		}
		rt, stopFn, writerExited, err := startDropTelemetryWithAudit(ctx, "unused", func(context.Context, string) ([]byte, error) { return nil, nil }, func(_ context.Context, _ droptelemetry.Config, onP func(droptelemetry.Packet), _ func(error)) (func(), error) {
			emit = onP
			return func() { close(closeNF) }, nil
		}, nil, 8, dropAuditCloseTimeout, func(droptelemetry.Packet) {
			close(enteredObs)
			<-releaseObs
		})
		beforeStartAuditWriter, stop = nil, stopFn
		require.True(t, err == nil && rt.SamplingStarted() && !rt.SamplingActive() && writerExited != nil)
		waitWithin(t, closeNF, 2*time.Second, "close handoff")
		emit(sampleBlockedPacket("10.0.0.5", 51112, 443))
		select {
		case <-writerExited:
			t.Fatal("audit writer closed while admitted callback still in flight")
		case <-time.After(25 * time.Millisecond):
		}
		release()
		waitWithin(t, emitDone, 2*time.Second, "callback return")
		waitWithin(t, writerExited, 2*time.Second, "writer exit")
		mustCompleteWithin(t, time.Second, "stop", stop)
		_ = log.Logger.Sync()
		require.True(t, count(telemetry.DropLossQueueFull) == 0 && len(readAuditLines(t, outPath)) == 1)
		base := useTestLog(t, "info", delayedPath)
		gated, unblock := newBlockingAuditLogger(slogger.Unsampled(base, nil), true)
		dropAuditBaseLogger = gated
		_, emitDel, _, stopDel, _ := startMockSampleDropTelemetry(t, t.Context(), nil, 8, dropAuditCloseTimeout)
		t.Cleanup(unblock)
		emitDel(sampleBlockedPacket("10.0.0.5", 52001, 443))
		waitWithin(t, gated.firstWriteStarted, 2*time.Second, "first write blocked")
		emitDel(sampleBlockedPacket("10.0.0.5", 52002, 443))
		time.Sleep(25 * time.Millisecond)
		beforeUnblock := time.Now().UTC()
		unblock()
		stopDel()
		_ = base.Sync()
		lines := readAuditLines(t, delayedPath)
		require.Len(t, lines, 2)
		keys := parseTopLevelJSONKeys(t, lines[1])
		obsAt, err1 := time.Parse(time.RFC3339Nano, keys["observed_at"][0].(string))
		tsAt, err2 := time.Parse("2006-01-02T15:04:05.000Z0700", keys["ts"][0].(string))
		require.True(t, err1 == nil && err2 == nil && !obsAt.After(beforeUnblock) && !tsAt.Before(beforeUnblock.Truncate(time.Millisecond)))
	})
	t.Run("inactive_audit_gating_and_write_error", func(t *testing.T) {
		count, outPath := newDropMetricCollector(t), filepath.Join(t.TempDir(), "warn-only.jsonl")
		useTestLog(t, "warn", outPath)
		var observed, resolveCalls atomic.Int64
		rtWarn, emit, _, stop, warnExited := startMockSampleDropTelemetry(t, t.Context(), func(netip.Addr) (string, bool) { resolveCalls.Add(1); return "s-guest", true }, 1, dropAuditCloseTimeout, func(droptelemetry.Packet) { observed.Add(1) })
		for i := range 50 {
			emit(sampleBlockedPacket("10.0.0.5", uint16(43000+i), uint16(3000+i)))
		}
		stop()
		_ = log.Logger.Sync()
		require.True(t, warnExited == nil && !dropAuditActive(rtWarn) && observed.Load() == 50 && count("") == 50 && resolveCalls.Load() == 0 && count(telemetry.DropLossQueueFull) == 0 && count(telemetry.DropLossWriteError) == 0 && len(readAuditLines(t, outPath)) == 0)
		useTestLog(t, "info", outPath)
		t.Setenv(droptelemetry.EnvMode, "sample")
		for _, e := range [][2]error{{errors.New("bind fail"), nil}, {nil, errors.New("probe fail")}} {
			rt, stopFB, exitedFB, err := startDropTelemetryWithAudit(t.Context(), "unused", func(context.Context, string) ([]byte, error) { return nil, e[1] }, func(context.Context, droptelemetry.Config, func(droptelemetry.Packet), func(error)) (func(), error) {
				return func() {}, e[0]
			}, nil, 8, dropAuditCloseTimeout)
			require.True(t, err == nil && exitedFB == nil && !dropAuditActive(rt))
			stopFB()
		}
		if _, err := os.Stat("/dev/full"); err != nil {
			t.Skip("/dev/full unavailable")
		}
		useTestLog(t, "info", "/dev/full")
		_, emitFull, _, stopFull, _ := startMockSampleDropTelemetry(t, t.Context(), nil, dropAuditQueueSize, dropAuditCloseTimeout)
		for i := range 201 {
			emitFull(sampleBlockedPacket("10.0.0.5", uint16(42000+i), uint16(2000+i)))
		}
		stopFull()
		require.EqualValues(t, 201, count(telemetry.DropLossWriteError))
	})
}
