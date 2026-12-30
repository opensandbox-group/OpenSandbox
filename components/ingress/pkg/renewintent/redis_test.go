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

package renewintent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const testQueueKey = "opensandbox:renew:intent:test"

// errorLogger forwards every error the publisher logs.
type errorLogger struct {
	nopLogger
	errs chan string
}

func (l errorLogger) With(...logger.Field) logger.Logger { return l }
func (l errorLogger) Errorf(msg string, _ ...any)        { l.errs <- msg }

func (l errorLogger) wait(t *testing.T) string {
	t.Helper()
	select {
	case msg := <-l.errs:
		return msg
	case <-time.After(10 * time.Second):
		t.Fatal("publisher never logged an error")
		return ""
	}
}

func newTestPublisher(t *testing.T) (*RedisPublisher, *miniredis.Miniredis, errorLogger) {
	t.Helper()
	mr := miniredis.RunT(t)
	options, err := redis.ParseURL("redis://" + mr.Addr())
	require.NoError(t, err)
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	log := errorLogger{errs: make(chan string, 1024)}
	pub := NewRedisPublisher(ctx, client, RedisPublisherConfig{
		QueueKey:    testQueueKey,
		QueueMaxLen: 100,
		MinInterval: time.Minute,
		Logger:      log,
	})
	t.Cleanup(func() {
		cancel()
		pub.Wait()
	})
	return pub, mr, log
}

// rejectCommand makes Redis answer one command with an error and serve the rest.
func rejectCommand(mr *miniredis.Miniredis, name string) {
	mr.Server().SetPreHook(func(c *server.Peer, cmd string, _ ...string) bool {
		if cmd != name {
			return false
		}
		c.WriteError("ERR injected failure")
		return true
	})
}

func TestPublishIntentRetriesAfterFailedPublish(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    func(*miniredis.Miniredis)
		restore func(*miniredis.Miniredis) error
	}{
		{
			name: "push rejected",
			fail: func(mr *miniredis.Miniredis) { rejectCommand(mr, "LPUSH") },
			restore: func(mr *miniredis.Miniredis) error {
				mr.Server().SetPreHook(nil)
				return nil
			},
		},
		{
			name:    "redis unreachable",
			fail:    (*miniredis.Miniredis).Close,
			restore: (*miniredis.Miniredis).Restart,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub, mr, log := newTestPublisher(t)

			tc.fail(mr)
			pub.PublishIntent("tenant-a", "sb-1", 8080, "/work")
			require.Equal(t, "renewintent: redis publish failed", log.wait(t))

			// Retries are spaced, so a busy sandbox does not hit a failing Redis once per request.
			require.False(t, shouldSendIntent(pub, "tenant-a", "sb-1"))

			// Once Redis recovers, traffic publishes again long before MinInterval ends.
			require.NoError(t, tc.restore(mr))
			require.Eventually(t, func() bool {
				pub.PublishIntent("tenant-a", "sb-1", 8080, "/work")
				items, err := mr.List(testQueueKey)
				return err == nil && len(items) == 1
			}, 5*time.Second, 10*time.Millisecond)

			// The successful publish throttles the sandbox again.
			require.False(t, shouldSendIntent(pub, "tenant-a", "sb-1"))
		})
	}
}

func TestPublishIntentKeepsThrottleWhenOnlyTrimFails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fail      func(*server.Peer)
		reconnect bool
	}{
		{
			name:      "trim rejected",
			fail:      func(c *server.Peer) { c.WriteError("ERR injected failure") },
			reconnect: true,
		},
		{name: "connection lost", fail: (*server.Peer).Close, reconnect: true},
		{name: "connection lost and reconnect times out", fail: (*server.Peer).Close},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub, mr, log := newTestPublisher(t)

			var trimmed atomic.Bool
			mr.Server().SetPreHook(func(c *server.Peer, cmd string, _ ...string) bool {
				if cmd == "LTRIM" {
					trimmed.Store(true)
					tc.fail(c)
					return true
				}
				// Leave the handshake of a new connection unanswered.
				return cmd == "HELLO" && trimmed.Load() && !tc.reconnect
			})
			pub.PublishIntent("tenant-a", "sb-1", 8080, "/work")
			require.Equal(t, "renewintent: redis queue trim failed", log.wait(t))
			mr.Server().SetPreHook(nil)

			// The intent was pushed exactly once, and an early retry would only
			// add a duplicate.
			require.Never(t, func() bool {
				pub.PublishIntent("tenant-a", "sb-1", 8080, "/work")
				items, err := mr.List(testQueueKey)
				return err != nil || len(items) != 1
			}, 1500*time.Millisecond, 10*time.Millisecond)
		})
	}
}
