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
	"bytes"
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
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/internal/safego"
)

type Runner func(context.Context, string) ([]byte, error)
type Binder func(context.Context, Config, func(Packet), func(error)) (func(), error)

// Runtime serializes counter reads with table replacement, including the
// final pre-replacement read and explicit baseline reset after success.
type Runtime struct {
	config Config
	probed atomic.Pointer[capabilities]
	table  string
	mu     sync.Mutex
	last   map[string]uint64
	read   func(context.Context) (map[string]uint64, error)
	record func(Reason, uint64)
}

var errCounterTableMissing = errors.New("drop counter table is absent")

func New(c Config, table string) *Runtime {
	r := &Runtime{config: c, table: table, last: make(map[string]uint64), record: func(reason Reason, n uint64) { telemetry.RecordBlockedPackets(string(reason), n) }}
	r.read = func(ctx context.Context) (map[string]uint64, error) {
		cmd := exec.CommandContext(ctx, "nft", "-j", "list", "counters", "table", "inet", table)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, e := cmd.Output()
		if e != nil {
			combined := stderr.String() + " " + string(out)
			if strings.Contains(combined, "No such file or directory") {
				return nil, errCounterTableMissing
			}
			return nil, fmt.Errorf("read drop counters: %w: %s", e, strings.TrimSpace(combined))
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
func (r *Runtime) pollLocked(ctx context.Context) {
	counts, err := r.read(ctx)
	if err != nil {
		if errors.Is(err, errCounterTableMissing) {
			return
		}
		log.Warnf("drop telemetry: %v", err)
		return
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
}

// Start may have published the probe results while we waited for mu.
func (r *Runtime) lockCounters() bool {
	if !r.capabilities().counters {
		return false
	}
	r.mu.Lock()
	if !r.capabilities().counters {
		r.mu.Unlock()
		return false
	}
	return true
}

func (r *Runtime) Poll(ctx context.Context) {
	if !r.lockCounters() {
		return
	}
	defer r.mu.Unlock()
	r.pollLocked(ctx)
}

type replacementContextKey struct{}

// BeginReplacement reads counters before lease planning and excludes periodic
// reads until finish. Only use the returned context within that guarded scope.
func (r *Runtime) BeginReplacement(ctx context.Context) (context.Context, func()) {
	if r == nil || ctx.Value(replacementContextKey{}) == r || !r.lockCounters() {
		return ctx, func() {}
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	r.pollLocked(readCtx)
	cancel()
	return context.WithValue(ctx, replacementContextKey{}, r), sync.OnceFunc(r.mu.Unlock)
}

// A replacement caller may already hold mu, so readers load an immutable snapshot.
func (r *Runtime) capabilities() capabilities {
	if r == nil {
		return capabilities{}
	}
	if caps := r.probed.Load(); caps != nil {
		return *caps
	}
	return r.config.requested()
}

// Enabled reports whether drop counter or packet-sample instrumentation is active.
func (r *Runtime) Enabled() bool {
	caps := r.capabilities()
	return caps.counters || caps.sampling
}

// Replacement callers must acquire BeginReplacement before rendering their script.
func (r *Runtime) Wrap(run Runner, reasonFor func(string) Reason) Runner {
	if !r.Enabled() {
		return run
	}
	return func(ctx context.Context, script string) ([]byte, error) {
		// Element updates and subject removal retain shared counters; owners serialize table writes.
		if counterPreserving(script) {
			return run(ctx, script)
		}
		if ctx.Value(replacementContextKey{}) != r && r.lockCounters() {
			defer r.mu.Unlock()
		}
		caps := r.capabilities()
		rendered, err := caps.instrument(script, r.table, r.config, reasonFor)
		if err != nil {
			return nil, &InstrumentError{Err: err}
		}
		out, err := run(ctx, rendered)
		if err == nil && caps.counters && (hasTableStatement(script, "delete", r.table) || hasTableStatement(script, "add", r.table)) {
			r.last = make(map[string]uint64)
		}
		return out, err
	}
}

const counterProbe = `create table inet opensandbox_drop_probe
add counter inet opensandbox_drop_probe probe
add chain inet opensandbox_drop_probe probe
add rule inet opensandbox_drop_probe probe counter name probe
delete table inet opensandbox_drop_probe
`

func samplingProbe(cfg Config) string {
	var b strings.Builder
	b.WriteString("create table inet opensandbox_drop_probe\nadd chain inet opensandbox_drop_probe probe\n")
	writeSampleRules(&b, "add rule inet opensandbox_drop_probe probe", cfg, "probe")
	b.WriteString("delete table inet opensandbox_drop_probe\n")
	return b.String()
}

// Start probes named counters and NFLOG independently. Call it once and wait
// for it to return before publishing the runtime to enforcement or polling
// callers. Without Start, rendering assumes the configured mode is supported.
func (r *Runtime) Start(parent context.Context, run Runner, bind Binder, onPacket func(Packet)) func() {
	if !r.Enabled() {
		return func() {}
	}
	cfg := r.config
	probe := func(script string) error {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		_, err := run(ctx, script)
		return err
	}
	err := probe(counterProbe)
	caps := capabilities{counters: err == nil}
	if err != nil {
		log.Warnf("drop telemetry: drop counters disabled (nft_counter probe failed): %v", err)
	}

	ctx, cancel := context.WithCancel(parent)
	var healthMu sync.Mutex
	var closeNF func()
	if cfg.Mode == Sample {
		// A receiver can fail before the probe completes. Ignore early packets,
		// but latch the first error even if the nft transaction succeeds.
		var ready bool
		var startupErr error
		closeNF, err = bind(ctx, cfg, func(p Packet) {
			healthMu.Lock()
			deliver := ready && ctx.Err() == nil
			if deliver {
				telemetry.SetDropSampler(true, "")
			}
			healthMu.Unlock()
			if deliver {
				onPacket(p)
			}
		}, func(err error) {
			healthMu.Lock()
			report := ready && ctx.Err() == nil
			transient := !ready && ctx.Err() == nil && isTransientReceiveError(err)
			if report {
				telemetry.SetDropSampler(false, "receive")
			} else if !ready && !transient && startupErr == nil {
				startupErr = err
			}
			healthMu.Unlock()
			if report || transient {
				log.Warnf("drop telemetry receiver: %v", err)
			}
		})
		cause := "bind"
		if err == nil {
			cause = "ruleset"
			err = probe(samplingProbe(cfg))
		}
		healthMu.Lock()
		switch {
		case ctx.Err() != nil:
			cause, err = "disabled", ctx.Err()
		case startupErr != nil:
			cause, err = "receive", startupErr
		case err == nil:
			cause = ""
			ready = true
			caps.sampling = true
		}
		telemetry.SetDropSampler(ready, cause)
		healthMu.Unlock()
		if err != nil {
			if closeNF != nil {
				closeNF()
				closeNF = nil
			}
			log.Warnf("drop telemetry: sampling disabled (cause=%s): %v", cause, err)
		}
	} else {
		telemetry.SetDropSampler(false, "disabled")
	}
	r.mu.Lock()
	r.probed.Store(&caps)
	r.mu.Unlock()
	if caps.counters {
		safego.Go(func() { r.pollCounters(ctx) })
	}

	stop := sync.OnceFunc(func() {
		cancel()
		// Serialize the final update with callbacks, but never hold healthMu
		// while closing a receiver that may be waiting for a callback.
		healthMu.Lock()
		telemetry.SetDropSampler(false, "disabled")
		healthMu.Unlock()
		if closeNF != nil {
			closeNF()
		}
	})
	stopOnCancel := context.AfterFunc(parent, stop)
	return func() {
		stopOnCancel()
		stop()
	}
}

func (r *Runtime) pollCounters(ctx context.Context) {
	ticker := time.NewTicker(r.config.Poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			r.Poll(pollCtx)
			cancel()
		}
	}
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
