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
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/safego"
)

const (
	dropAuditQueueSize    = 1024
	dropAuditCloseTimeout = time.Second
)

type dropAuditRecord struct {
	packet     droptelemetry.Packet
	observedAt time.Time
	subjectID  string
	hasSubject bool
}

type dropAuditWriter struct {
	source, logger            slogger.Logger
	sidecarSandboxID          string
	queueSize, head, count    int
	closeTimeout              time.Duration
	fullOrClosed              atomic.Bool
	mu                        sync.Mutex
	buf                       []dropAuditRecord
	closed, timedOut, started bool
	deadline                  time.Time
	notify, exited            chan struct{}
	stop                      func()
}

func dropAuditSourceLogger() slogger.Logger {
	if dropAuditBaseLogger != nil {
		return dropAuditBaseLogger
	}
	return log.Logger
}
func dropAuditActive(rt *droptelemetry.Runtime) bool {
	return rt != nil && rt.SamplingActive() && slogger.InfoEnabled(dropAuditSourceLogger())
}
func newDropAuditLogger(base slogger.Logger) slogger.Logger {
	return slogger.Unsampled(base, func(error) { telemetry.RecordDropTelemetryDropped(telemetry.DropLossWriteError) })
}

func newDropAuditWriter(base slogger.Logger, sidecarSandboxID string, queueSize int, closeTimeout time.Duration) *dropAuditWriter {
	if queueSize <= 0 {
		queueSize = dropAuditQueueSize
	}
	if closeTimeout <= 0 {
		closeTimeout = dropAuditCloseTimeout
	}
	w := &dropAuditWriter{
		source: base, sidecarSandboxID: sidecarSandboxID, queueSize: queueSize, closeTimeout: closeTimeout,
		notify: make(chan struct{}, 1), exited: make(chan struct{}),
	}
	w.stop = sync.OnceFunc(func() {
		deadline := time.Now().Add(w.closeTimeout)
		w.mu.Lock()
		w.closed, w.deadline = true, deadline
		w.fullOrClosed.Store(true)
		started := w.started
		w.mu.Unlock()
		if !started {
			return
		}
		w.signal()
		if rem := time.Until(deadline); rem > 0 {
			timer := time.NewTimer(rem)
			defer timer.Stop()
			select {
			case <-w.exited:
			case <-timer.C:
			}
		}
		// stop owns discarding and counting pending un-claimed rows via w.mu.
		w.mu.Lock()
		w.timedOut = true
		dropped := w.count
		clear(w.buf)
		w.head, w.count = 0, 0
		w.mu.Unlock()
		if dropped > 0 {
			telemetry.RecordDropTelemetryDroppedN(telemetry.DropLossQueueFull, int64(dropped))
		}
		w.signal()
	})
	return w
}

func (w *dropAuditWriter) start() {
	w.mu.Lock()
	if w.started || w.closed {
		w.mu.Unlock()
		return
	}
	w.logger, w.started = newDropAuditLogger(w.source), true
	w.mu.Unlock()
	safego.Go(w.run)
}
func (w *dropAuditWriter) signal() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *dropAuditWriter) enqueue(p droptelemetry.Packet, resolve func(netip.Addr) (string, bool)) {
	if w.fullOrClosed.Load() {
		telemetry.RecordDropTelemetryDropped(telemetry.DropLossQueueFull)
		return
	}
	rec := dropAuditRecord{packet: p, observedAt: time.Now().UTC()}
	if resolve != nil {
		rec.subjectID, rec.hasSubject = resolve(p.SrcIP)
	}
	w.mu.Lock()
	if w.closed || w.count >= w.queueSize {
		w.mu.Unlock()
		telemetry.RecordDropTelemetryDropped(telemetry.DropLossQueueFull)
		return
	}
	if w.buf == nil {
		w.buf = make([]dropAuditRecord, w.queueSize)
	}
	w.buf[(w.head+w.count)%w.queueSize] = rec
	w.count++
	if w.count >= w.queueSize {
		w.fullOrClosed.Store(true)
	}
	w.mu.Unlock()
	w.signal()
}

func (w *dropAuditWriter) next() (dropAuditRecord, bool, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut {
		return dropAuditRecord{}, false, false
	}
	if w.count == 0 {
		return dropAuditRecord{}, false, !w.closed
	}
	if w.closed && !w.deadline.IsZero() && !time.Now().Before(w.deadline) {
		return dropAuditRecord{}, false, false
	}
	rec := w.buf[w.head]
	w.buf[w.head] = dropAuditRecord{}
	w.head = (w.head + 1) % w.queueSize
	w.count--
	if !w.closed {
		w.fullOrClosed.Store(false)
	}
	return rec, true, true
}

func (w *dropAuditWriter) run() {
	defer close(w.exited)
	var fields [10]slogger.Field
	for {
		rec, ok, keepGoing := w.next()
		if ok {
			w.logger.With(fillBlockedPacketFields(fields[:0], rec, w.sidecarSandboxID)...).Infof("egress blocked IP")
			continue
		}
		if !keepGoing {
			return
		}
		<-w.notify
	}
}

func startDropTelemetry(ctx context.Context, table string, run droptelemetry.Runner, resolve func(netip.Addr) (string, bool), observers ...func(droptelemetry.Packet)) (*droptelemetry.Runtime, func(), error) {
	rt, stop, _, err := startDropTelemetryWithAudit(ctx, table, run, droptelemetry.Bind, resolve, dropAuditQueueSize, dropAuditCloseTimeout, observers...)
	return rt, stop, err
}

var beforeStartAuditWriter func(*droptelemetry.Runtime)

func startDropTelemetryWithAudit(ctx context.Context, table string, run droptelemetry.Runner, bind droptelemetry.Binder, resolve func(netip.Addr) (string, bool), queueSize int, closeTimeout time.Duration, observers ...func(droptelemetry.Packet)) (*droptelemetry.Runtime, func(), <-chan struct{}, error) {
	cfg, err := droptelemetry.Parse(os.Getenv)
	if err != nil {
		return nil, func() {}, nil, err
	}
	if cfg.Mode == droptelemetry.Off {
		return nil, func() {}, nil, nil
	}
	sourceLogger := dropAuditSourceLogger()
	var pendingWriter *dropAuditWriter
	if cfg.Mode == droptelemetry.Sample && slogger.InfoEnabled(sourceLogger) {
		var sidecarSandboxID string
		if resolve == nil {
			sidecarSandboxID = os.Getenv(constants.EnvSandboxID)
		}
		pendingWriter = newDropAuditWriter(sourceLogger, sidecarSandboxID, queueSize, closeTimeout)
	}
	rt := droptelemetry.New(cfg, table)
	stopRuntime := rt.Start(ctx, run, bind, func(p droptelemetry.Packet) {
		for _, observe := range observers {
			observe(p)
		}
		telemetry.RecordBlockedSample(string(p.Reason))
		if pendingWriter != nil {
			pendingWriter.enqueue(p, resolve)
		}
	})
	var activeWriter *dropAuditWriter
	var writerExited <-chan struct{}
	if beforeStartAuditWriter != nil {
		beforeStartAuditWriter(rt)
	}
	if pendingWriter != nil && rt.SamplingStarted() {
		pendingWriter.start()
		activeWriter, writerExited = pendingWriter, pendingWriter.exited
	}
	stopDone := make(chan struct{})
	stop := sync.OnceFunc(func() {
		close(stopDone)
		stopRuntime()
		if activeWriter != nil {
			activeWriter.stop()
		}
	})
	if activeWriter != nil {
		safego.Go(func() {
			select {
			case <-ctx.Done():
				stop()
			case <-stopDone:
			}
		})
	}
	return rt, stop, writerExited, nil
}

func startDropTelemetryWith(ctx context.Context, table string, run droptelemetry.Runner, bind droptelemetry.Binder, audit func(droptelemetry.Packet)) (*droptelemetry.Runtime, func(), error) {
	cfg, err := droptelemetry.Parse(os.Getenv)
	if err != nil {
		return nil, func() {}, err
	}
	if cfg.Mode == droptelemetry.Off {
		return nil, func() {}, nil
	}
	rt := droptelemetry.New(cfg, table)
	return rt, rt.Start(ctx, run, bind, audit), nil
}

func isReservedDropAuditKey(key string) bool {
	switch key {
	case "level", "ts", "logger", "msg", "opensandbox.event", "observed_at", "sandbox_id", "subject_id", "src_ip", "src_port", "dst_ip", "dst_port", "proto", "reason":
		return true
	}
	return false
}

func fillBlockedPacketFields(dst []slogger.Field, rec dropAuditRecord, sidecarSandboxID string) []slogger.Field {
	p := rec.packet
	dst = append(dst,
		slogger.Field{Key: "opensandbox.event", Value: "egress.blocked_ip"}, slogger.Field{Key: "observed_at", Value: rec.observedAt.UTC().Format(time.RFC3339Nano)},
		slogger.Field{Key: "src_ip", Value: p.SrcIP.String()}, slogger.Field{Key: "src_port", Value: p.SrcPort},
		slogger.Field{Key: "dst_ip", Value: p.DstIP.String()}, slogger.Field{Key: "dst_port", Value: p.DstPort},
		slogger.Field{Key: "proto", Value: p.Proto}, slogger.Field{Key: "reason", Value: string(p.Reason)},
	)
	sandboxID := sidecarSandboxID
	if rec.hasSubject {
		dst = append(dst, slogger.Field{Key: "subject_id", Value: rec.subjectID})
		sandboxID = strings.TrimPrefix(rec.subjectID, "s-")
	}
	return append(dst, slogger.Field{Key: "sandbox_id", Value: sandboxID})
}

func auditBlockedPacket(p droptelemetry.Packet, resolve func(netip.Addr) (string, bool)) {
	telemetry.RecordBlockedSample(string(p.Reason))
	rec, sidecarSandboxID := dropAuditRecord{packet: p, observedAt: time.Now().UTC()}, ""
	if resolve != nil {
		rec.subjectID, rec.hasSubject = resolve(p.SrcIP)
	} else {
		sidecarSandboxID = os.Getenv(constants.EnvSandboxID)
	}
	var fields [10]slogger.Field
	newDropAuditLogger(dropAuditSourceLogger()).With(fillBlockedPacketFields(fields[:0], rec, sidecarSandboxID)...).Infof("egress blocked IP")
}

func subjectDropResolver(reg *subject.MemoryRegistry) func(netip.Addr) (string, bool) {
	return func(ip netip.Addr) (string, bool) {
		s, ok := reg.ResolveSourceIP(ip)
		return string(s), ok
	}
}
