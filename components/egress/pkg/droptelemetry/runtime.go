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

package droptelemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	"github.com/alibaba/opensandbox/internal/safego"
)

type Runner func(context.Context, string) ([]byte, error)
type Binder func(context.Context, Config, func(Packet), func(error)) (func(), error)

// Runtime serializes counter reads with table replacement, including the
// final pre-replacement read and explicit baseline reset after success.
type Runtime struct {
	config Config
	table  string
	mu     sync.Mutex
	last   map[string]uint64
	read   func(context.Context) (map[string]uint64, error)
	record func(Reason, uint64)

	warnMu          sync.RWMutex
	warnSink        func(string, ...any)
	samplingStarted atomic.Bool
	samplingActive  atomic.Bool
	pollerDone      chan struct{}
	warnDone        chan struct{}
	warnCh          chan string
	onTryPollSkip   func()
}

func (r *Runtime) warnf(format string, args ...any) {
	r.warnMu.RLock()
	sink := r.warnSink
	r.warnMu.RUnlock()
	if sink != nil {
		sink(format, args...)
		return
	}
	log.Warnf(format, args...)
}

var errCounterTableMissing = errors.New("drop counter table is absent")

func New(c Config, table string) *Runtime {
	r := &Runtime{config: c, table: table, last: make(map[string]uint64), record: func(reason Reason, n uint64) { telemetry.RecordBlockedPackets(string(reason), n) }}
	r.read = func(ctx context.Context) (map[string]uint64, error) {
		out, e := exec.CommandContext(ctx, "nft", "-j", "list", "counters", "table", "inet", table).CombinedOutput()
		if e != nil {
			if strings.Contains(string(out), "No such file or directory") {
				return nil, errCounterTableMissing
			}
			return nil, fmt.Errorf("read drop counters: %w: %s", e, out)
		}
		return ParseCounters(out)
	}
	return r
}
func ParseCounters(data []byte) (map[string]uint64, error) {
	var doc struct {
		NFTables []struct {
			Counter *struct {
				Name    string `json:"name"`
				Packets uint64 `json:"packets"`
			} `json:"counter"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	out := make(map[string]uint64)
	for _, item := range doc.NFTables {
		if item.Counter != nil {
			if _, ok := reasonForCounter(item.Counter.Name); ok {
				out[item.Counter.Name] = item.Counter.Packets
			}
		}
	}
	return out, nil
}
func (r *Runtime) pollLocked(ctx context.Context) error {
	counts, err := r.read(ctx)
	if err != nil {
		if errors.Is(err, errCounterTableMissing) {
			return nil
		}
		return err
	}
	for name, n := range counts {
		old := r.last[name]
		delta := n
		if n >= old {
			delta = n - old
		}
		if delta > 0 {
			reason, _ := reasonForCounter(name)
			r.record(reason, delta)
		}
	}
	r.last = counts
	return nil
}

// Mode returns the effective telemetry mode (reflecting counter fallback after startup probe failure).
func (r *Runtime) Mode() Mode {
	if r == nil {
		return Off
	}
	r.mu.Lock()
	m := r.config.Mode
	r.mu.Unlock()
	if m == "" {
		return Off
	}
	return m
}

// SamplingStarted reports whether kernel drop sampling started cleanly and may have admitted callbacks.
func (r *Runtime) SamplingStarted() bool {
	return r != nil && r.samplingStarted.Load()
}

// SamplingActive reports whether kernel drop sampling started cleanly and has not stopped or failed terminally.
func (r *Runtime) SamplingActive() bool {
	return r != nil && r.samplingActive.Load()
}

// Poll reads current nft drop counters and records positive deltas.
func (r *Runtime) Poll(ctx context.Context) { r.poll(ctx, false) }

// poll optionally skips ticks when r.mu is already held (e.g. during BeginReplacement)
// so the periodic poller never parks behind replacement I/O after stop().
func (r *Runtime) poll(ctx context.Context, tryLock bool) {
	if r == nil || ctx.Err() != nil {
		return
	}
	if tryLock {
		if !r.mu.TryLock() {
			if r.onTryPollSkip != nil {
				r.onTryPollSkip()
			}
			return
		}
	} else {
		r.mu.Lock()
	}
	if r.config.Mode == Off || r.config.Mode == "" || ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	err := r.pollLocked(ctx)
	r.mu.Unlock()
	if err != nil {
		r.warnf("drop telemetry: %v", err)
	}
}

type replacementContextKey struct{}

// BeginReplacement reads counters before lease planning and excludes periodic
// reads until finish. Only use the returned context within that guarded scope.
func (r *Runtime) BeginReplacement(ctx context.Context) (context.Context, func()) {
	if r == nil {
		return ctx, func() {}
	}
	if ctx.Value(replacementContextKey{}) == r {
		return ctx, func() {}
	}
	r.mu.Lock()
	if r.config.Mode == Off || r.config.Mode == "" {
		r.mu.Unlock()
		return ctx, func() {}
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	err := r.pollLocked(readCtx)
	cancel()
	if err != nil {
		r.warnf("drop telemetry: %v", err)
	}
	return context.WithValue(ctx, replacementContextKey{}, r), sync.OnceFunc(r.mu.Unlock)
}

// Replacement callers must acquire BeginReplacement before rendering their script.
func (r *Runtime) Wrap(run Runner, reasonFor func(string) Reason) Runner {
	if r == nil {
		return run
	}
	return func(ctx context.Context, script string) ([]byte, error) {
		// Element updates and subject removal retain shared counters; owners serialize table writes.
		if counterPreserving(script) {
			return run(ctx, script)
		}
		if ctx.Value(replacementContextKey{}) != r {
			r.mu.Lock()
			defer r.mu.Unlock()
		}
		if r.config.Mode == Off || r.config.Mode == "" {
			return run(ctx, script)
		}
		rendered, err := Instrument(script, r.table, r.config, reasonFor)
		if err != nil {
			return nil, &InstrumentError{Err: err}
		}
		replace := hasTableStatement(script, "delete", r.table)
		create := hasTableStatement(script, "add", r.table)
		out, err := run(ctx, rendered)
		if err == nil && (create || replace) {
			r.last = make(map[string]uint64)
		}
		return out, err
	}
}

// Start binds before probing nft support. Failed sampling never changes the
// enforcement transaction: subsequent scripts are rendered in counter mode.
func (r *Runtime) Start(ctx context.Context, run Runner, bind Binder, onPacket func(Packet)) func() {
	if r == nil {
		return func() {}
	}
	r.samplingStarted.Store(false)
	r.samplingActive.Store(false)
	r.mu.Lock()
	cfg := r.config
	r.mu.Unlock()
	if cfg.Mode == Off || cfg.Mode == "" {
		return func() {}
	}
	stop := func() {}
	// Keep callback admission and shutdown isolated from r.mu so slow counter
	// reads or table replacements never block NFLOG callbacks or stop().
	var cbMu sync.Mutex
	stopped := false
	samplingReady := false
	receiverFailed := false
	var terminalErr error
	var inFlight sync.WaitGroup
	runCtx, cancelRun := context.WithCancel(ctx)

	// Install a bounded non-blocking warning worker for all active modes (counter,
	// sample, and bind/probe fallback) so BeginReplacement/Poll/NFLOG warnings never
	// wedge on a blocked shared log sink.
	warnCh := make(chan string, 32)
	warnLog := log.Logger
	warnDone := make(chan struct{})
	r.warnCh = warnCh
	r.warnDone = warnDone
	r.warnMu.Lock()
	r.warnSink = func(format string, args ...any) {
		if runCtx.Err() != nil || len(warnCh) == cap(warnCh) {
			return
		}
		select {
		case warnCh <- fmt.Sprintf(format, args...):
		default:
		}
	}
	r.warnMu.Unlock()
	safego.Go(func() {
		defer close(warnDone)
		for {
			select {
			case <-runCtx.Done():
				return
			case msg := <-warnCh:
				if runCtx.Err() != nil {
					return
				}
				warnLog.Warnf("%s", msg)
			}
		}
	})

	if cfg.Mode == Sample {
		closeNF, err := bind(runCtx, cfg, func(p Packet) {
			cbMu.Lock()
			active := samplingReady && !stopped && !receiverFailed && runCtx.Err() == nil
			if active {
				telemetry.SetDropSampler(true, "")
				inFlight.Add(1)
			}
			cbMu.Unlock()
			if active {
				defer inFlight.Done()
				onPacket(p)
			}
		}, func(err error) {
			cbMu.Lock()
			if isTerminalReceiveError(err) && !stopped && runCtx.Err() == nil {
				receiverFailed = true
				r.samplingActive.Store(false)
				if terminalErr == nil {
					terminalErr = err
				}
			}
			active := samplingReady && !stopped && runCtx.Err() == nil
			if active {
				if !errors.Is(err, errDecodePacket) {
					telemetry.SetDropSampler(false, "receive")
				}
				inFlight.Add(1)
			}
			cbMu.Unlock()
			if !active {
				return
			}
			defer inFlight.Done()
			if errors.Is(err, errDecodePacket) {
				telemetry.RecordDropTelemetryDropped(telemetry.DropLossDecode)
				return
			}
			if isOverrunError(err) {
				telemetry.RecordDropTelemetryDropped(telemetry.DropLossNFLOGOverrun)
			}
			r.warnf("drop telemetry receiver: %v", err)
		})
		cause := "bind"
		if err == nil {
			cause = "ruleset"
			probeCtx, cancel := context.WithTimeout(runCtx, 5*time.Second)
			probe := fmt.Sprintf("add table inet opensandbox_drop_probe\nadd counter inet opensandbox_drop_probe probe\nadd chain inet opensandbox_drop_probe probe\nadd rule inet opensandbox_drop_probe probe limit rate %s burst %d packets counter name probe log group %d snaplen 128 prefix \"osb:probe\"\ndelete table inet opensandbox_drop_probe\n", cfg.Rate, cfg.Burst, cfg.Group)
			_, err = run(probeCtx, probe)
			cancel()
		}
		if err != nil {
			if closeNF != nil {
				closeNF()
			}
			r.mu.Lock()
			r.config.Mode = Counter
			r.mu.Unlock()
			cbMu.Lock()
			if !stopped {
				telemetry.SetDropSampler(false, cause)
			}
			cbMu.Unlock()
			r.warnf("drop telemetry: sampling disabled (cause=%s): %v", cause, err)
		} else {
			stop = closeNF
			var startupTermErr error
			cbMu.Lock()
			if !stopped && runCtx.Err() == nil {
				if receiverFailed {
					telemetry.SetDropSampler(false, "receive")
					startupTermErr = terminalErr
				} else {
					samplingReady = true
					r.samplingStarted.Store(true)
					r.samplingActive.Store(true)
					telemetry.SetDropSampler(true, "")
				}
			}
			cbMu.Unlock()
			if startupTermErr != nil {
				r.warnf("drop telemetry receiver: %v", startupTermErr)
			}
		}
	} else {
		cbMu.Lock()
		telemetry.SetDropSampler(false, "disabled")
		cbMu.Unlock()
	}
	pollerDone := make(chan struct{})
	r.pollerDone = pollerDone
	safego.Go(func() {
		defer close(pollerDone)
		ticker := time.NewTicker(cfg.Poll)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				cbMu.Lock()
				if !stopped {
					stopped = true
					r.samplingActive.Store(false)
					telemetry.SetDropSampler(false, "disabled")
				}
				cbMu.Unlock()
				return
			case <-ticker.C:
				pollCtx, cancel := context.WithTimeout(runCtx, 5*time.Second)
				r.poll(pollCtx, true)
				cancel()
			}
		}
	})
	return sync.OnceFunc(func() {
		cbMu.Lock()
		stopped = true
		r.samplingActive.Store(false)
		telemetry.SetDropSampler(false, "disabled")
		cbMu.Unlock()
		cancelRun()
		if stop != nil {
			stop()
		}
		inFlight.Wait()
	})
}

func hasTableStatement(script, verb, table string) bool {
	for _, line := range strings.Split(script, "\n") {
		f := strings.Fields(line)
		if len(f) >= 4 && f[0] == verb && f[1] == "table" && f[2] == "inet" && f[3] == table {
			return true
		}
	}
	return false
}

// InstrumentError identifies a rendering rejection before the runner was invoked.
type InstrumentError struct{ Err error }

func (e *InstrumentError) Error() string { return e.Err.Error() }
func (e *InstrumentError) Unwrap() error { return e.Err }

func counterPreserving(script string) bool {
	found := false
	for _, line := range strings.Split(script, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) < 5 || strings.ContainsAny(line, ";#") {
			return false
		}
		if !(f[1] == "element" && (f[0] == "add" || f[0] == "delete")) &&
			!(f[1] == "chain" && (f[0] == "delete" || f[0] == "flush")) &&
			!(f[0] == "delete" && f[1] == "set") {
			return false
		}
		found = true
	}
	return found
}
