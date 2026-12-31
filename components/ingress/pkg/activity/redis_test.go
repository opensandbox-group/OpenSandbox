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

package activity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	internaltelemetry "github.com/alibaba/opensandbox/internal/telemetry"
	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
)

func newTestRecorder(t *testing.T, minInterval time.Duration) (*RedisRecorder, *miniredis.Miniredis, *atomic.Int64) {
	t.Helper()
	mr := miniredis.RunT(t)
	options, err := redis.ParseURL("redis://" + mr.Addr())
	require.NoError(t, err)
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	recorder, err := NewRedisRecorder(ctx, client, RedisConfig{
		TTL:         30 * time.Minute,
		MinInterval: minInterval,
		NowMillis:   now.Load,
		Logger:      mustLogger(),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		recorder.Wait()
	})
	return recorder, mr, &now
}

func TestNewRedisRecorderRejectsInvalidConfig(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = client.Close() })

	_, err := NewRedisRecorder(context.Background(), nil, RedisConfig{TTL: time.Minute, Logger: mustLogger()})
	require.ErrorContains(t, err, "Redis client is required")

	_, err = NewRedisRecorder(context.Background(), client, RedisConfig{TTL: time.Minute})
	require.ErrorContains(t, err, "Logger is required")

	_, err = NewRedisRecorder(context.Background(), client, RedisConfig{TTL: 0, Logger: mustLogger()})
	require.ErrorContains(t, err, "TTL must be at least one second")

	// A sub-second TTL would truncate to EX 0, which Redis rejects on every
	// write.
	_, err = NewRedisRecorder(context.Background(), client, RedisConfig{TTL: 500 * time.Millisecond, Logger: mustLogger()})
	require.ErrorContains(t, err, "TTL must be at least one second")

	_, err = NewRedisRecorder(context.Background(), client, RedisConfig{TTL: time.Minute, MinInterval: -time.Second, Logger: mustLogger()})
	require.ErrorContains(t, err, "cannot be negative")
}

func mustLogger() logger.Logger {
	return logger.MustNew(logger.Config{Level: "error"})
}

func waitForValue(t *testing.T, mr *miniredis.Miniredis, key string) string {
	t.Helper()
	for range 200 {
		if value, err := mr.Get(key); err == nil && value != "" {
			return value
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("activity key %s never appeared", key)
	return ""
}

func TestActivityRecordWritesTimestampWithTTL(t *testing.T) {
	recorder, mr, now := newTestRecorder(t, 0)

	recorder.Record("tenant-a", "sb-1")
	value := waitForValue(t, mr, KeyPrefix+":sb-1")
	require.Equal(t, strconv.FormatInt(now.Load(), 10), value)

	ttl := mr.TTL(KeyPrefix + ":sb-1")
	require.Greater(t, ttl, 29*time.Minute)
}

func TestActivityMonotonicMaxNeverRegresses(t *testing.T) {
	recorder, mr, now := newTestRecorder(t, 0)
	base := now.Load()

	recorder.Record("tenant-a", "sb-1")
	waitForValue(t, mr, KeyPrefix+":sb-1")

	now.Store(base - 500) // an out-of-order older observation must not regress the key
	recorder.Record("tenant-a", "sb-1")
	time.Sleep(100 * time.Millisecond)

	value, err := mr.Get(KeyPrefix + ":sb-1")
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(base, 10), value)
}

func TestActivityCoalescesWritesPerSandbox(t *testing.T) {
	recorder, mr, now := newTestRecorder(t, time.Second)
	base := now.Load()

	recorder.Record("tenant-a", "sb-1")
	waitForValue(t, mr, KeyPrefix+":sb-1")

	now.Store(base + 500) // within the one-second min interval: dropped by coalescing
	recorder.Record("tenant-a", "sb-1")
	time.Sleep(100 * time.Millisecond)

	value, err := mr.Get(KeyPrefix + ":sb-1")
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(base, 10), value)

	now.Store(base + 1_500) // beyond the min interval: recorded
	recorder.Record("tenant-a", "sb-1")
	for range 200 {
		if value, _ := mr.Get(KeyPrefix + ":sb-1"); value == strconv.FormatInt(base+1_500, 10) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("activity key never advanced past the min interval")
}

func TestActivityKeyNamespacesPerSandbox(t *testing.T) {
	recorder, mr, _ := newTestRecorder(t, 0)

	recorder.Record("tenant-a", "sb-1")
	recorder.Record("tenant-a", "sb-2")
	waitForValue(t, mr, KeyPrefix+":sb-1")
	waitForValue(t, mr, KeyPrefix+":sb-2")
}

func TestActivityBatchingFlushesEveryObservation(t *testing.T) {
	recorder, mr, now := newTestRecorder(t, 0)
	const sandboxes = 150 // spans multiple pipeline batches (batch size 64)

	base := now.Load()
	for i := range sandboxes {
		now.Store(base + int64(i)*(int64(i)+1)/2) // strictly increasing so every write wins the max
		recorder.Record("tenant-a", fmt.Sprintf("sb-%d", i))
	}

	for i := range sandboxes {
		key := KeyPrefix + ":" + fmt.Sprintf("sb-%d", i)
		value := waitForValue(t, mr, key)
		require.Equal(t, strconv.FormatInt(base+int64(i)*(int64(i)+1)/2, 10), value)
	}
}

// collectDroppedWrites returns a reader for the exported dropped-writes metric.
func collectDroppedWrites(t *testing.T) func() int64 {
	t.Helper()
	var mu sync.Mutex
	var droppedTotal int64
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req collectormetrics.ExportMetricsServiceRequest
		if proto.Unmarshal(body, &req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		for _, rm := range req.ResourceMetrics {
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name == "ingress.activity.writes_dropped" {
						for _, dp := range m.GetSum().GetDataPoints() {
							droppedTotal = dp.GetAsInt()
						}
					}
				}
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", collector.URL+"/v1/metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_COMPRESSION", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "cumulative")
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "3600000")
	shutdown, initErr := telemetry.Init(context.Background())
	require.NoError(t, initErr)
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	return func() int64 {
		require.NoError(t, internaltelemetry.ForceFlush(context.Background()))
		mu.Lock()
		defer mu.Unlock()
		return droppedTotal
	}
}

func TestActivityReportBatchOutcomeCountsPerCommandErrors(t *testing.T) {
	dropped := collectDroppedWrites(t)
	recorder, _, _ := newTestRecorder(t, 0)
	batch := make([]observation, 3)

	okCmd := redis.NewCmd(context.Background())
	failCmd := redis.NewCmd(context.Background())
	failCmd.SetErr(errors.New("ERR OOM command not allowed"))

	// Partial pipeline failure: 2 of 3 commands succeeded, only 1 was dropped.
	recorder.reportBatchOutcome(batch, []redis.Cmder{okCmd, failCmd, okCmd}, failCmd.Err())
	require.Equal(t, int64(1), dropped())

	// Transport-level failure without per-command replies drops the whole batch (+3 = 4).
	recorder.reportBatchOutcome(batch, nil, errors.New("connection reset"))
	require.Equal(t, int64(4), dropped())
}

func TestActivityRetriesAfterFailedWrite(t *testing.T) {
	recorder, mr, now := newTestRecorder(t, time.Minute)
	base := now.Load()

	mr.SetError("ERR injected failure")
	recorder.Record("tenant-a", "sb-1")
	require.Eventually(t, func() bool { return recorder.lastWarnUnix.Load() != 0 },
		2*time.Second, 5*time.Millisecond, "the write never failed")
	mr.SetError("")

	// Retries are spaced, so a busy sandbox does not hit a failing Redis once per request.
	require.False(t, recorder.shouldRecord(observation{namespace: "tenant-a", sandboxID: "sb-1", atMillis: base + 500}))

	// Traffic is recorded again long before MinInterval ends.
	now.Store(base + 2_000)
	recorder.Record("tenant-a", "sb-1")
	value := waitForValue(t, mr, KeyPrefix+":sb-1")
	require.Equal(t, strconv.FormatInt(base+2_000, 10), value)
}

func TestActivityFailedCommandReleasesOnlyItsSandbox(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	recorder := &RedisRecorder{
		cfg:       RedisConfig{MinInterval: time.Minute, Logger: mustLogger()},
		nowMillis: now.Load,
	}
	written := observation{namespace: "tenant-a", sandboxID: "written", atMillis: now.Load()}
	answered := observation{namespace: "tenant-a", sandboxID: "answered", atMillis: now.Load()}
	lost := observation{namespace: "tenant-a", sandboxID: "lost", atMillis: now.Load()}
	batch := []observation{written, answered, lost}
	for _, obs := range batch {
		require.True(t, recorder.shouldRecord(obs))
	}

	okCmd := redis.NewCmd(context.Background())
	// The script found a newer timestamp, then a go-redis retry failed.
	answeredCmd := redis.NewCmd(context.Background())
	answeredCmd.SetVal(int64(0))
	answeredCmd.SetErr(context.DeadlineExceeded)
	failCmd := redis.NewCmd(context.Background())
	failCmd.SetErr(errors.New("ERR injected failure"))
	recorder.reportBatchOutcome(batch, []redis.Cmder{okCmd, answeredCmd, failCmd}, context.DeadlineExceeded)

	for i := range batch {
		batch[i].atMillis += 2_000
	}
	require.False(t, recorder.shouldRecord(batch[0]))
	require.False(t, recorder.shouldRecord(batch[1]))
	require.True(t, recorder.shouldRecord(batch[2]))
}

func TestActivityScriptLossKeepsConfirmedWrites(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failing     string // command rejected once the script is lost
		disconnect  bool   // on the third command, leaving reconnects unanswered
		wantEvals   int64
		wantDropped int64
	}{
		{name: "reload fails", failing: "SCRIPT", wantEvals: 3, wantDropped: 2},
		{name: "replay fails", failing: "EVALSHA", wantEvals: 4, wantDropped: 2},
		{name: "replay succeeds", wantEvals: 4, wantDropped: 1},
		{name: "connection lost and reconnect times out", disconnect: true, wantEvals: 3, wantDropped: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dropped := collectDroppedWrites(t)
			recorder, mr, now := newTestRecorder(t, time.Minute)
			_, err := recorder.loadedScriptSHA(context.Background())
			require.NoError(t, err)

			// The first pipeline writes one observation, loses the script on the
			// second and fails the third for an unrelated reason.
			var evals atomic.Int64
			mr.Server().SetPreHook(func(c *server.Peer, cmd string, _ ...string) bool {
				if cmd == "EVALSHA" {
					evals.Add(1)
				}
				switch n := evals.Load(); {
				case cmd == "EVALSHA" && n == 2:
					c.WriteError("NOSCRIPT No matching script. Please use EVAL.")
				case cmd == "EVALSHA" && n == 3 && tc.disconnect:
					c.Close()
				case cmd == "HELLO" && n == 3 && tc.disconnect:
					// No reply: the reconnect hangs until it times out.
				case cmd == "EVALSHA" && n == 3, cmd == tc.failing && n > 2:
					c.WriteError("ERR injected failure")
				default:
					return false
				}
				return true
			})

			base := now.Load()
			batch := []observation{
				{namespace: "tenant-a", sandboxID: "written", atMillis: base},
				{namespace: "tenant-a", sandboxID: "missed", atMillis: base},
				{namespace: "tenant-a", sandboxID: "rejected", atMillis: base},
			}
			for _, obs := range batch {
				require.True(t, recorder.shouldRecord(obs))
			}
			recorder.doRecordBatch(batch)

			replayed := tc.wantDropped == 1
			require.Equal(t, tc.wantEvals, evals.Load())
			require.Equal(t, tc.wantDropped, dropped())
			require.True(t, mr.Exists(KeyPrefix+":written"))
			require.Equal(t, replayed, mr.Exists(KeyPrefix+":missed"))

			// Only the lost writes may be retried after one second.
			recordsAt := func(sandboxID string, elapsed time.Duration) bool {
				return recorder.shouldRecord(observation{
					namespace: "tenant-a", sandboxID: sandboxID, atMillis: base + elapsed.Milliseconds(),
				})
			}
			require.False(t, recordsAt("missed", 999*time.Millisecond))
			require.Equal(t, !replayed, recordsAt("missed", time.Second))
			require.True(t, recordsAt("rejected", time.Second))
			require.False(t, recordsAt("written", 59*time.Second))
		})
	}
}

func TestActivityRetriesAfterQueueFull(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	// No background workers: capacity 1 saturates the queue deterministically.
	recorder := &RedisRecorder{
		cfg:       RedisConfig{MinInterval: time.Minute},
		ch:        make(chan observation, 1),
		nowMillis: now.Load,
	}

	recorder.Record("tenant-a", "occupant")
	recorder.Record("tenant-a", "sb-1")
	require.Equal(t, "occupant", (<-recorder.ch).sandboxID)

	now.Add(2_000)
	recorder.Record("tenant-a", "sb-1")
	require.Len(t, recorder.ch, 1)
	require.Equal(t, "sb-1", (<-recorder.ch).sandboxID)
}
