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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestConfig(t *testing.T) {
	c, e := Parse(func(string) string { return "" })
	require.NoError(t, e)
	require.Equal(t, DefaultConfig(), c)
	for _, tc := range []struct{ key, value string }{{EnvMode, "bad"}} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			_, e := Parse(func(k string) string {
				if k == tc.key {
					return tc.value
				}
				if k == EnvMode {
					return "sample"
				}
				return ""
			})
			require.Error(t, e)
		})
	}
	c, e = Parse(func(k string) string {
		if k == EnvRate {
			return "bad"
		}
		return ""
	})
	require.NoError(t, e)
	require.Equal(t, Off, c.Mode)
}
func TestCounterDeltasAndReplacement(t *testing.T) {
	c := DefaultConfig()
	c.Mode = Counter
	r := New(c, "test")
	values := map[string]uint64{"deny_set": 10, "dot": 2}
	var total uint64
	var order []string
	r.read = func(context.Context) (map[string]uint64, error) { order = append(order, "read"); return values, nil }
	r.record = func(_ Reason, n uint64) { total += n }
	r.Poll(context.Background())
	require.EqualValues(t, 12, total)
	values = map[string]uint64{"deny_set": 15, "dot": 1}
	r.Poll(context.Background())
	require.EqualValues(t, 18, total)
	values = map[string]uint64{"deny_set": 18, "dot": 1}
	run := r.Wrap(func(context.Context, string) ([]byte, error) { order = append(order, "apply"); return nil, nil }, func(string) Reason { return DefaultDeny })
	ctx, finish := r.BeginReplacement(context.Background())
	_, e := run(ctx, "delete table inet test\nadd table inet test\n")
	finish()
	require.NoError(t, e)
	require.Equal(t, []string{"read", "read", "read", "apply"}, order)
	require.EqualValues(t, 21, total)
	values = map[string]uint64{"deny_set": 20}
	r.Poll(context.Background())
	require.EqualValues(t, 41, total, "explicit reset catches new value above old baseline")
	// Failed transactions retain the prior baseline, including the pre-read.
	fail := r.Wrap(func(context.Context, string) ([]byte, error) { return nil, errors.New("failed") }, nil)
	ctx, finish = r.BeginReplacement(context.Background())
	_, e = fail(ctx, "delete table inet test\nadd table inet test\n")
	finish()
	require.Error(t, e)
	values = map[string]uint64{"deny_set": 22}
	r.Poll(context.Background())
	require.EqualValues(t, 43, total)
	r.read = func(context.Context) (map[string]uint64, error) { return nil, errors.New("read failed") }
	r.Poll(context.Background())
	require.EqualValues(t, 43, total)
}

func TestRuntimeCapabilities(t *testing.T) {
	const table = "delete table inet test\nadd table inet test\n"
	const chain = "add chain inet test output\n"
	const match = "add rule inet test output ip daddr @deny_v4"
	const drop = match + " drop\n"
	const counted = match + " counter name \"deny_set\" drop\n"
	const samples = match + " meta l4proto tcp tcp flags & (syn | ack) == syn limit rate 20/second burst 40 packets log group 3085 snaplen 128 prefix \"osb:deny_set\"\n" +
		match + " meta l4proto udp limit rate 20/second burst 40 packets log group 3085 snaplen 128 prefix \"osb:deny_set\"\n"
	var declarations string
	for _, reason := range reasons {
		declarations += "add counter inet test " + string(reason) + "\n"
	}

	for _, tc := range []struct {
		name     string
		mode     Mode
		counters bool
		cause    string
		want     string
	}{
		{"both", Sample, true, "", table + declarations + chain + samples + counted},
		{"sampling only", Sample, false, "", table + chain + samples + drop},
		{"bind failed", Sample, true, "bind", table + declarations + chain + counted},
		{"ruleset failed", Sample, true, "ruleset", table + declarations + chain + counted},
		{"neither bind nor counters", Sample, false, "bind", table + chain + drop},
		{"neither ruleset nor counters", Sample, false, "ruleset", table + chain + drop},
		{"counter mode", Counter, true, "disabled", table + declarations + chain + counted},
		{"counter unavailable", Counter, false, "disabled", table + chain + drop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := dropMetricReader(t)
			prior := log.Logger
			capture := &dropWarningCapture{Logger: prior}
			log.Logger = capture
			t.Cleanup(func() { log.Logger = prior })

			cfg := DefaultConfig()
			cfg.Mode, cfg.Poll = tc.mode, time.Hour
			r := New(cfg, "test")
			reads := 0
			r.read = func(context.Context) (map[string]uint64, error) {
				reads++
				return nil, nil
			}
			var steps []string
			var emit func(Packet)
			closed, received := 0, 0
			run := func(_ context.Context, script string) ([]byte, error) {
				if strings.Contains(script, "counter") {
					steps = append(steps, "counter")
					require.Equal(t, `create table inet opensandbox_drop_probe
add counter inet opensandbox_drop_probe probe
add chain inet opensandbox_drop_probe probe
add rule inet opensandbox_drop_probe probe counter name probe
delete table inet opensandbox_drop_probe
`, script)
					if !tc.counters {
						return nil, errors.New("Could not process rule: No such file or directory")
					}
				} else {
					steps = append(steps, "sampling")
					require.Equal(t, `create table inet opensandbox_drop_probe
add chain inet opensandbox_drop_probe probe
add rule inet opensandbox_drop_probe probe meta l4proto tcp tcp flags & (syn | ack) == syn limit rate 20/second burst 40 packets log group 3085 snaplen 128 prefix "osb:probe"
add rule inet opensandbox_drop_probe probe meta l4proto udp limit rate 20/second burst 40 packets log group 3085 snaplen 128 prefix "osb:probe"
delete table inet opensandbox_drop_probe
`, script)
					if tc.cause == "ruleset" {
						return nil, errors.New("log unsupported")
					}
				}
				return nil, nil
			}
			bind := func(_ context.Context, _ Config, packet func(Packet), _ func(error)) (func(), error) {
				steps = append(steps, "bind")
				if tc.cause == "bind" {
					return nil, errors.New("bind failed")
				}
				emit = packet
				return func() { closed++ }, nil
			}
			stop := r.Start(t.Context(), run, bind, func(Packet) { received++ })
			defer stop()
			wantSteps := []string{"counter"}
			if tc.mode == Sample {
				wantSteps = append(wantSteps, "bind")
				if tc.cause != "bind" {
					wantSteps = append(wantSteps, "sampling")
				}
			}
			require.Equal(t, wantSteps, steps)
			sampling := tc.cause == ""
			require.Equal(t, tc.counters || sampling, r.Enabled())
			if !tc.counters {
				require.Contains(t, strings.Join(capture.warnings, "\n"), "drop counters disabled")
			}
			if emit != nil {
				emit(Packet{})
			}
			if sampling {
				require.Zero(t, closed)
				require.Equal(t, 1, received)
				requireSampler(t, reader, 1, "")
			} else {
				require.Zero(t, received)
				requireSampler(t, reader, 0, tc.cause)
				if tc.cause == "ruleset" {
					require.Equal(t, 1, closed, "failed probe must release the receiver immediately")
				}
			}

			r.Poll(t.Context())
			ctx, finish := r.BeginReplacement(t.Context())
			var applied string
			apply := r.Wrap(func(_ context.Context, script string) ([]byte, error) {
				applied = script
				return nil, nil
			}, func(string) Reason {
				require.True(t, tc.counters || sampling, "disabled telemetry must not classify rules")
				return DenySet
			})
			_, err := apply(ctx, table+chain+drop)
			finish()
			require.NoError(t, err)
			require.Equal(t, tc.want, applied)
			if tc.counters {
				require.Equal(t, 2, reads, "manual poll and pre-replacement read")
			} else {
				require.NotContains(t, applied, "counter")
				require.Zero(t, reads)
			}
			stop()
			if emit != nil {
				require.Equal(t, 1, closed)
			}
			requireSampler(t, reader, 0, "disabled")
		})
	}
}

func TestCounterPollingAndSamplerCancellation(t *testing.T) {
	for _, counters := range []bool{true, false} {
		t.Run(fmt.Sprintf("counters=%t", counters), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader := dropMetricReader(t)
				cfg := DefaultConfig()
				cfg.Mode, cfg.Poll = Sample, time.Second
				r := New(cfg, "test")
				reads, closed := 0, 0
				r.read = func(context.Context) (map[string]uint64, error) {
					reads++
					return nil, nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stop := r.Start(ctx, func(_ context.Context, script string) ([]byte, error) {
					if !counters && strings.Contains(script, "counter") {
						return nil, errors.New("no nft_counter")
					}
					return nil, nil
				}, func(context.Context, Config, func(Packet), func(error)) (func(), error) {
					return func() { closed++ }, nil
				}, nil)
				defer stop()
				time.Sleep(2 * cfg.Poll)
				synctest.Wait()
				if counters {
					require.Equal(t, 2, reads)
				} else {
					require.Zero(t, reads)
				}
				requireSampler(t, reader, 1, "")
				cancel()
				synctest.Wait()
				require.Equal(t, 1, closed)
				requireSampler(t, reader, 0, "disabled")
				stop()
				require.Equal(t, 1, closed)
			})
		})
	}
}

func TestParseCounters(t *testing.T) {
	counts, e := ParseCounters([]byte(`{"nftables":[{"metainfo":{}},{"counter":{"name":"deny_set","packets":9}},{"counter":{"name":"osb_123_subject_input_deny","packets":3}},{"counter":{"name":"other","packets":4}}]}`))
	require.NoError(t, e)
	require.Equal(t, map[string]uint64{"deny_set": 9}, counts)
	_, e = ParseCounters([]byte("bad"))
	require.Error(t, e)
}
func TestInstrumentOwnershipAndUnmapped(t *testing.T) {
	c := DefaultConfig()
	c.Mode = Sample
	s := "add table inet test\nadd chain inet test subj_a\nadd rule inet test subj_a drop\n"
	got, e := Instrument(s, "test", c, func(string) Reason { return DefaultDeny })
	require.NoError(t, e)
	require.Equal(t, len(reasons), strings.Count(got, "add counter"))
	require.Contains(t, got, "counter name \"default_deny\"")
	got, e = Instrument("flush chain inet test subj_a\nadd rule inet test subj_a drop\n", "test", c, func(string) Reason { return DefaultDeny })
	require.NoError(t, e)
	require.NotContains(t, got, "add counter")
	_, e = Instrument(s, "test", c, func(string) Reason { return "" })
	require.ErrorContains(t, e, "unmapped drop rule")
}

type dropWarningCapture struct {
	slogger.Logger
	warnings []string
	onWarn   func()
}

func (l *dropWarningCapture) Warnf(format string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
	if l.onWarn != nil {
		l.onWarn()
	}
}
func TestMissingCounterTableIsQuiet(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nft")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho 'Error: No such file or directory' >&2\nexit 1\n"), 0700))
	t.Setenv("PATH", dir)
	prior := log.Logger
	capture := &dropWarningCapture{Logger: prior}
	log.Logger = capture
	t.Cleanup(func() { log.Logger = prior })
	cfg := DefaultConfig()
	cfg.Mode = Counter
	r := New(cfg, "test")
	r.last = map[string]uint64{"deny_set": 7}
	r.Poll(context.Background())
	require.Empty(t, capture.warnings)
	require.Equal(t, map[string]uint64{"deny_set": 7}, r.last, "missing observation must not advance the baseline")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho 'Error: Operation not permitted' >&2\nexit 1\n"), 0700))
	r.Poll(context.Background())
	require.Len(t, capture.warnings, 1)
	require.Contains(t, capture.warnings[0], "Operation not permitted")
}
func TestPreReplacementReadHasIndependentDeadline(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Counter
	r := New(cfg, "test")
	applyCtx, cancel := context.WithCancel(context.Background())
	cancel()
	r.read = func(ctx context.Context) (map[string]uint64, error) {
		require.NoError(t, ctx.Err(), "counter read must not inherit an expired apply context")
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		remaining := time.Until(deadline)
		require.Greater(t, remaining, time.Second)
		require.LessOrEqual(t, remaining, 2*time.Second)
		return map[string]uint64{}, nil
	}
	apply := r.Wrap(func(ctx context.Context, _ string) ([]byte, error) {
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		return nil, ctx.Err()
	}, nil)
	readCtx, finish := r.BeginReplacement(applyCtx)
	defer finish()
	_, err := apply(readCtx, "delete table inet test\n")
	require.ErrorIs(t, err, context.Canceled)
}
func TestInstrumentTableFlagsDeclaresCounters(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Counter
	got, err := Instrument("add table inet test { flags owner; }\nadd chain inet test egress\nadd rule inet test egress drop\n", "test", cfg, func(string) Reason { return DefaultDeny })
	require.NoError(t, err)
	require.Equal(t, len(reasons), strings.Count(got, "add counter inet test"))
	require.Less(t, strings.Index(got, "add counter"), strings.Index(got, "add rule"))
}

func TestReplacementExcludesPollingUntilCommit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Counter
	r := New(cfg, "test")
	var order []string
	var packets, total uint64 = 10, 0
	r.read = func(context.Context) (map[string]uint64, error) {
		order = append(order, "read")
		return map[string]uint64{"deny_set": packets}, nil
	}
	r.record = func(_ Reason, n uint64) { total += n }
	ctx, finish := r.BeginReplacement(context.Background())
	defer func() {
		if finish != nil {
			finish()
		}
	}()
	started, done := make(chan struct{}), make(chan struct{})
	go func() { close(started); r.Poll(context.Background()); close(done) }()
	<-started
	select {
	case <-done:
		t.Fatal("periodic read interleaved with replacement planning")
	case <-time.After(20 * time.Millisecond):
	}
	apply := r.Wrap(func(context.Context, string) ([]byte, error) {
		order = append(order, "apply")
		packets = 12
		return nil, nil
	}, nil)
	_, err := apply(ctx, "delete table inet test\nadd table inet test\n")
	require.NoError(t, err)
	finish()
	finish = nil
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("polling did not resume after commit")
	}
	require.Equal(t, []string{"read", "apply", "read"}, order)
	require.EqualValues(t, 22, total, "successful replacement resets the counter baseline")
}

func dropMetricReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	prior := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(prior)
		telemetry.SetDropSampler(false, "disabled")
		_ = provider.Shutdown(context.Background())
	})
	require.NoError(t, telemetry.RegisterDropMetrics())
	return reader
}

func requireSampler(t *testing.T, reader *sdkmetric.ManualReader, value int64, cause string) {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "egress.drop_telemetry.sampler_up" {
				dp := m.Data.(metricdata.Gauge[int64]).DataPoints[0]
				require.Equal(t, value, dp.Value)
				got, ok := dp.Attributes.Value("cause")
				require.True(t, ok)
				require.Equal(t, cause, got.AsString())
				return
			}
		}
	}
	t.Fatal("sampler gauge missing")
}

func TestSamplerReceiveErrorDuringProbe(t *testing.T) {
	reader := dropMetricReader(t)
	prior := log.Logger
	capture := &dropWarningCapture{Logger: prior}
	log.Logger = capture
	t.Cleanup(func() { log.Logger = prior })
	cfg := DefaultConfig()
	cfg.Mode, cfg.Poll = Sample, time.Hour
	r := New(cfg, "test")
	var packet func(Packet)
	var failure func(error)
	closed, delivered := 0, 0
	stop := r.Start(t.Context(), func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "log group") {
			failure(errors.New("receiver terminated during probe"))
			packet(Packet{})
		}
		return nil, nil
	}, func(_ context.Context, _ Config, hook func(Packet), errfn func(error)) (func(), error) {
		packet, failure = hook, errfn
		return func() { closed++ }, nil
	}, func(Packet) { delivered++ })
	defer stop()

	require.Equal(t, 1, closed)
	requireSampler(t, reader, 0, "receive")
	require.Contains(t, strings.Join(capture.warnings, "\n"), "sampling disabled (cause=receive): receiver terminated during probe")
	packet(Packet{})
	require.Zero(t, delivered)
	requireSampler(t, reader, 0, "receive")
	apply := r.Wrap(func(_ context.Context, script string) ([]byte, error) {
		require.Equal(t, "add rule inet test output counter name \"default_deny\" drop\n", script)
		return nil, nil
	}, func(string) Reason { return DefaultDeny })
	_, err := apply(t.Context(), "add rule inet test output drop\n")
	require.NoError(t, err)
	stop()
	require.Equal(t, 1, closed)
	requireSampler(t, reader, 0, "disabled")
}

func TestSamplerStopWithCallbacksInFlight(t *testing.T) {
	reader := dropMetricReader(t)
	cfg := DefaultConfig()
	cfg.Mode, cfg.Poll = Sample, time.Hour
	entered, release := make(chan struct{}, 2), make(chan struct{})
	block := func() {
		entered <- struct{}{}
		<-release
	}
	waitForCallback := func() {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("receiver callback did not run")
		}
	}
	prior := log.Logger
	log.Logger = &dropWarningCapture{Logger: prior, onWarn: block}
	t.Cleanup(func() { log.Logger = prior })

	var callbacks sync.WaitGroup
	var packet func(Packet)
	var failure func(error)
	stop := New(cfg, "test").Start(t.Context(), func(context.Context, string) ([]byte, error) {
		return nil, nil
	}, func(_ context.Context, _ Config, hook func(Packet), errfn func(error)) (func(), error) {
		packet, failure = hook, errfn
		return func() {
			// Closing the receiver can wait for both callbacks to return.
			defer func() {
				close(release)
				callbacks.Wait()
			}()
			requireSampler(t, reader, 0, "disabled")
		}, nil
	}, func(Packet) { block() })
	defer stop()

	callbacks.Go(func() { failure(errors.New("transient receive error")) })
	waitForCallback()
	requireSampler(t, reader, 0, "receive")
	callbacks.Go(func() { packet(Packet{}) })
	waitForCallback()
	requireSampler(t, reader, 1, "")
	stop()
	requireSampler(t, reader, 0, "disabled")
}

func TestSamplerRecoversAfterReceiveError(t *testing.T) {
	reader := dropMetricReader(t)
	cfg := DefaultConfig()
	cfg.Mode = Sample
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var packet func(Packet)
	var failure func(error)
	stop := New(cfg, "test").Start(ctx, func(context.Context, string) ([]byte, error) { return nil, nil }, func(_ context.Context, _ Config, hook func(Packet), errfn func(error)) (func(), error) {
		packet, failure = hook, errfn
		return func() {}, nil
	}, func(Packet) {})
	defer stop()
	requireSampler(t, reader, 1, "")
	failure(errors.New("transient receive error"))
	requireSampler(t, reader, 0, "receive")
	packet(Packet{})
	requireSampler(t, reader, 1, "")
	stop()
	requireSampler(t, reader, 0, "disabled")
	cancel()
	packet(Packet{})
	failure(errors.New("late receive error"))
	requireSampler(t, reader, 0, "disabled")
}

func TestDropMetricReasonSetMatches(t *testing.T) {
	want := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		want = append(want, string(reason))
	}
	require.ElementsMatch(t, want, telemetry.DropReasons())
	reader := dropMetricReader(t)
	for _, reason := range reasons {
		telemetry.RecordBlockedSample(string(reason))
	}
	telemetry.RecordBlockedSample("unbounded-input")
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "egress.blocked.samples" {
				points := m.Data.(metricdata.Sum[int64]).DataPoints
				require.Len(t, points, len(reasons)+1)
				for _, dp := range points {
					r, _ := dp.Attributes.Value("reason")
					require.True(t, ValidReason(Reason(r.AsString())) || r.AsString() == "unknown")
				}
				return
			}
		}
	}
	t.Fatal("sample counter missing")
}

func TestReplacementReleaseIsIdempotent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Counter
	r := New(cfg, "test")
	r.read = func(context.Context) (map[string]uint64, error) { return nil, nil }
	_, release := r.BeginReplacement(context.Background())
	release()
	require.NotPanics(t, release)
	r.Poll(context.Background())
}

func TestFallbackConcurrentWithReaders(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Sample
	r := New(cfg, "test")
	r.read = func(context.Context) (map[string]uint64, error) {
		if !r.Enabled() {
			t.Error("read counters after fallback")
		}
		return nil, nil
	}
	ctx := t.Context()
	const script = "add rule inet test output drop\n"
	classify := func(string) Reason { return DefaultDeny }
	instrumented, err := Instrument(script, "test", cfg, classify)
	require.NoError(t, err)
	apply := r.Wrap(func(_ context.Context, rendered string) ([]byte, error) {
		want := script
		if r.Enabled() {
			want = instrumented
		}
		if rendered != want {
			t.Errorf("inconsistent rendering during fallback: got %q, want %q", rendered, want)
		}
		return nil, nil
	}, classify)
	var wg sync.WaitGroup
	started := make(chan struct{})
	wg.Go(func() {
		for i := range 100 {
			r.Poll(ctx)
			if _, err := apply(ctx, script); err != nil {
				t.Error(err)
			}
			if i == 0 {
				close(started)
			}
		}
	})
	<-started
	stop := r.Start(ctx, func(context.Context, string) ([]byte, error) {
		return nil, errors.New("counter unsupported")
	}, func(context.Context, Config, func(Packet), func(error)) (func(), error) {
		return nil, errors.New("bind failed")
	}, nil)
	stop()
	wg.Wait()
	require.False(t, r.Enabled())
	_, err = apply(ctx, script)
	require.NoError(t, err)
}

func TestLegacySamplingVariablesIgnored(t *testing.T) {
	prefix := strings.TrimSuffix(EnvRate, "RATE")
	c, err := Parse(func(key string) string {
		switch key {
		case EnvMode:
			return "sample"
		case prefix + "GROUP", prefix + "BURST":
			return "invalid"
		default:
			return ""
		}
	})
	require.NoError(t, err)
	want := DefaultConfig()
	want.Mode = Sample
	require.Equal(t, want, c)
}

func TestRateDerivesBurst(t *testing.T) {
	for _, tc := range []struct {
		rate  string
		burst uint32
	}{{"20/second", 40}, {"1/day", 2}, {"500/second", 1000}, {"86400000/day", 1000}} {
		t.Run(tc.rate, func(t *testing.T) {
			c, err := Parse(func(key string) string {
				switch key {
				case EnvMode:
					return "sample"
				case EnvRate:
					return tc.rate
				default:
					return ""
				}
			})
			require.NoError(t, err)
			require.Equal(t, tc.burst, c.Burst)
			require.EqualValues(t, 3085, c.Group)
		})
	}
}

func TestTuningBudgetsAndWhitespace(t *testing.T) {
	for _, rate := range []string{"1000/second", "60000/minute", "3600000/hour", "86400000/day"} {
		cfg, err := Parse(func(k string) string {
			if k == EnvMode {
				return " SAMPLE "
			}
			if k == EnvRate {
				return " " + rate + " "
			}
			if k == EnvPoll {
				return " 1h "
			}
			return ""
		})
		require.NoError(t, err)
		require.Equal(t, Sample, cfg.Mode)
		require.Equal(t, rate, cfg.Rate)
		require.Equal(t, time.Hour, cfg.Poll)
	}
	for _, rate := range []string{"1001/second", "60001/minute", "3600001/hour", "86400001/day", "4294967295/second", "1/second; drop", "bad"} {
		cfg, err := Parse(func(k string) string {
			if k == EnvMode {
				return "sample"
			}
			if k == EnvRate {
				return rate
			}
			return ""
		})
		require.NoError(t, err)
		require.Equal(t, DefaultConfig().Rate, cfg.Rate)
		require.Equal(t, DefaultConfig().Burst, cfg.Burst)
	}
	for _, poll := range []string{"1ns", "1ms", "999ms", "1h1ns", "-1s", "bad"} {
		cfg, err := Parse(func(k string) string {
			if k == EnvMode {
				return "counter"
			}
			if k == EnvPoll {
				return poll
			}
			return ""
		})
		require.NoError(t, err)
		require.Equal(t, DefaultConfig().Poll, cfg.Poll)
	}
	cfg, err := Parse(func(k string) string {
		if k == EnvMode {
			return "sample"
		}
		if k == EnvPoll {
			return " 1s "
		}
		return ""
	})
	require.NoError(t, err)
	require.Equal(t, time.Second, cfg.Poll)
	_, err = Parse(func(k string) string { require.Equal(t, EnvMode, k); return " OFF " })
	require.NoError(t, err)
}

func TestElementsOnlyBypassAccounting(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Counter
	r := New(cfg, "test")
	r.last["deny_set"] = 7
	r.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := r.Wrap(func(context.Context, string) ([]byte, error) { return nil, nil }, nil)(context.Background(), "add element inet test dyn { 192.0.2.1 timeout 5s }\n")
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		r.mu.Unlock()
		<-done
		t.Fatal("element update waited for accounting")
	}
	require.EqualValues(t, 7, r.last["deny_set"])
	r.mu.Unlock()
	for _, script := range []string{"add element inet test dyn { 192.0.2.1 }; delete table inet test", "add element inet test dyn { 192.0.2.1 }\ndelete table inet test", "add counter inet test deny_set", "flush table inet test"} {
		require.False(t, counterPreserving(script), script)
	}
}

func TestInstrumentIgnoresForeignTables(t *testing.T) {
	foreign := "add table inet other\nadd chain inet other subj_foreign\nadd rule inet other subj_foreign meta mark 123 drop\n"
	for _, mode := range []Mode{Counter, Sample} {
		cfg := DefaultConfig()
		cfg.Mode = mode
		script := "add table inet test\nadd chain inet test subj_a\nadd rule inet test subj_a drop\n" + foreign
		got, err := Instrument(script, "test", cfg, func(line string) Reason { require.NotContains(t, line, "other"); return DefaultDeny })
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(got, foreign))
		require.Equal(t, len(reasons), strings.Count(got, "add counter"))
	}
}

func TestRemovalBypassesReplacementLock(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = Counter
	r := New(cfg, "test")
	r.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := r.Wrap(func(context.Context, string) ([]byte, error) { return nil, nil }, nil)(context.Background(), "delete element inet test dispatch { 10.0.0.5 }\nflush chain inet test subj_a\ndelete chain inet test subj_a\ndelete set inet test dyn\n")
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		r.mu.Unlock()
		<-done
		t.Fatal("incremental removal waited for replacement lock")
	}
	r.mu.Unlock()
}

func TestReplacementBaselineOnReadAndApplyFailures(t *testing.T) {
	for _, readFails := range []bool{false, true} {
		for _, outcome := range []string{"success", "failure", "canceled"} {
			t.Run(fmt.Sprint(readFails)+"/"+outcome, func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.Mode = Counter
				r := New(cfg, "test")
				var total uint64
				r.record = func(_ Reason, n uint64) { total += n }
				r.read = func(context.Context) (map[string]uint64, error) { return map[string]uint64{"deny_set": 10}, nil }
				r.Poll(context.Background())
				r.read = func(context.Context) (map[string]uint64, error) {
					if readFails {
						return nil, errors.New("read failed")
					}
					return map[string]uint64{"deny_set": 20}, nil
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				guarded, finish := r.BeginReplacement(ctx)
				run := r.Wrap(func(context.Context, string) ([]byte, error) {
					if outcome == "canceled" {
						cancel()
						return nil, ctx.Err()
					}
					if outcome == "failure" {
						return nil, errors.New("apply failed")
					}
					return nil, nil
				}, nil)
				_, err := run(guarded, "delete table inet test\nadd table inet test\n")
				finish()
				if outcome == "success" {
					require.NoError(t, err)
					require.Empty(t, r.last)
				} else {
					require.Error(t, err)
					want := uint64(20)
					if readFails {
						want = 10
					}
					require.Equal(t, want, r.last["deny_set"])
				}
				before := total
				next := uint64(25)
				if outcome == "success" {
					next = 3
				}
				r.read = func(context.Context) (map[string]uint64, error) { return map[string]uint64{"deny_set": next}, nil }
				r.Poll(context.Background())
				r.Poll(context.Background())
				if outcome == "success" {
					require.Equal(t, before+3, total)
				} else {
					require.EqualValues(t, 25, total)
				}
			})
		}
	}
}

func TestSamplingCallbacksRequireProbeSuccess(t *testing.T) {
	for _, success := range []bool{false, true} {
		cfg := DefaultConfig()
		cfg.Mode = Sample
		cfg.Poll = time.Hour
		runtime := New(cfg, "opensandbox")
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		var deliver func(Packet)
		bind := func(_ context.Context, _ Config, onPacket func(Packet), _ func(error)) (func(), error) {
			deliver = onPacket
			deliver(Packet{}) // The receiver can run before the ruleset probe finishes.
			return func() { deliver(Packet{}) }, nil
		}
		run := func(_ context.Context, script string) ([]byte, error) {
			if !strings.Contains(script, "log group") {
				return nil, nil
			}
			deliver(Packet{})
			if !success {
				return nil, errors.New("probe failed")
			}
			return nil, nil
		}
		stop := runtime.Start(ctx, run, bind, func(Packet) { calls++ })
		require.Zero(t, calls)
		deliver(Packet{})
		expected := 0
		if success {
			expected = 1
		}
		require.Equal(t, expected, calls)
		stop()
		deliver(Packet{})
		require.Equal(t, expected, calls, "stopped or degraded sampling must not feed detection")
		cancel()
	}
}
