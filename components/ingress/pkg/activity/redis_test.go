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
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
)

func newTestRecorder(t *testing.T, minInterval time.Duration) (*RedisRecorder, *miniredis.Miniredis, *atomic.Int64) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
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

func TestActivityReportBatchOutcomeCountsPerCommandErrors(t *testing.T) {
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

	recorder, _, _ := newTestRecorder(t, 0)
	batch := make([]observation, 3)

	okCmd := redis.NewCmd(context.Background())
	failCmd := redis.NewCmd(context.Background())
	failCmd.SetErr(errors.New("ERR OOM command not allowed"))

	// Partial pipeline failure: 2 of 3 commands succeeded, only 1 was dropped.
	recorder.reportBatchOutcome(batch, []redis.Cmder{okCmd, failCmd, okCmd}, failCmd.Err())
	require.NoError(t, internaltelemetry.ForceFlush(context.Background()))
	mu.Lock()
	require.Equal(t, int64(1), droppedTotal)
	mu.Unlock()

	// Transport-level failure without per-command replies drops the whole batch (+3 = 4).
	recorder.reportBatchOutcome(batch, nil, errors.New("connection reset"))
	require.NoError(t, internaltelemetry.ForceFlush(context.Background()))
	mu.Lock()
	require.Equal(t, int64(4), droppedTotal)
	mu.Unlock()
}
