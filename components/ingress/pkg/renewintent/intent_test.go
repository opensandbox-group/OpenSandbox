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
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewIntent(t *testing.T) {
	intent := NewIntent("tenant-a", "sb-123", 8080, "/api/foo")
	assert.Equal(t, "tenant-a", intent.Namespace)
	assert.Equal(t, "sb-123", intent.SandboxID)
	assert.Equal(t, 8080, intent.Port)
	assert.Equal(t, "/api/foo", intent.RequestURI)
	assert.NotEmpty(t, intent.ObservedAt)
}

func shouldSendIntent(p *RedisPublisher, namespace, sandboxID string) bool {
	ok, _ := p.reserveIntentSlot(namespace, sandboxID, time.Now())
	return ok
}

func TestThrottleKeyIncludesNamespace(t *testing.T) {
	publisher := &RedisPublisher{cfg: RedisPublisherConfig{MinInterval: time.Minute}}
	assert.True(t, shouldSendIntent(publisher, "tenant-a", "same-id"))
	assert.False(t, shouldSendIntent(publisher, "tenant-a", "same-id"))
	assert.True(t, shouldSendIntent(publisher, "tenant-b", "same-id"))
}

func TestIntent_JSONRoundTrip(t *testing.T) {
	intent := NewIntent("tenant-a", "my-sandbox", 80, "/")
	data, err := json.Marshal(intent)
	assert.NoError(t, err)
	var decoded Intent
	err = json.Unmarshal(data, &decoded)
	assert.NoError(t, err)
	assert.Equal(t, intent.SandboxID, decoded.SandboxID)
	assert.Equal(t, intent.Port, decoded.Port)
	assert.Equal(t, intent.RequestURI, decoded.RequestURI)
}

func TestIntent_JSONHasRequiredFields(t *testing.T) {
	intent := NewIntent("tenant-a", "id", 0, "")
	data, err := json.Marshal(intent)
	assert.NoError(t, err)
	var m map[string]interface{}
	err = json.Unmarshal(data, &m)
	assert.NoError(t, err)
	for _, key := range []string{"namespace", "sandbox_id", "observed_at"} {
		_, ok := m[key]
		assert.True(t, ok, "missing required JSON field %q", key)
	}
}

func TestRedisPublisherThrottlesBeforeEnqueueAndHandlesNilLogger(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())

	const queueKey = "opensandbox:renew:intent:test"
	pub := NewRedisPublisher(ctx, client, RedisPublisherConfig{
		QueueKey:    queueKey,
		QueueMaxLen: 5,
		MinInterval: time.Minute,
		Logger:      nil, // must default safely without panicking
	})
	t.Cleanup(func() {
		cancel()
		pub.Wait()
	})

	// Flood one already-throttled sandbox far beyond publishChanCap (8192);
	// coalescing before channel enqueue must keep the queue free for other sandboxes.
	for range publishChanCap * 2 {
		pub.PublishIntent("tenant-a", "noisy-sb", 8080, "/ping")
	}
	for i := range 6 {
		pub.PublishIntent("tenant-a", fmt.Sprintf("other-sb-%d", i), 8080, "/work")
	}

	require.Eventually(t, func() bool {
		items, err := mr.List(queueKey)
		return err == nil && len(items) == 5
	}, 2*time.Second, 5*time.Millisecond)

	// Closing miniredis forces a Redis publish error; nil-defaulted Logger must not panic.
	mr.Close()
	pub.PublishIntent("tenant-a", "after-close", 8080, "/work")
	time.Sleep(30 * time.Millisecond)
}

func TestShouldSendIntentAtomicUnderConcurrency(t *testing.T) {
	publisher := &RedisPublisher{cfg: RedisPublisherConfig{MinInterval: 20 * time.Millisecond}}
	require.True(t, shouldSendIntent(publisher, "tenant-a", "sb-race"))
	time.Sleep(25 * time.Millisecond)

	const callers = 32
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			if shouldSendIntent(publisher, "tenant-a", "sb-race") {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	require.Equal(t, int32(1), wins.Load(), "only one concurrent caller may win after MinInterval expires")
}

func TestPublishIntentRollsBackThrottleWhenQueueFull(t *testing.T) {
	// No background workers: capacity 1 lets us deterministically saturate p.ch.
	pub := &RedisPublisher{
		cfg: RedisPublisherConfig{MinInterval: time.Minute},
		ch:  make(chan intentReq, 1),
	}

	// Fill the single slot with an unrelated sandbox.
	pub.PublishIntent("tenant-a", "occupant", 8080, "/hold")
	require.Len(t, pub.ch, 1)

	// Brand-new key dropped due to full channel must roll back its reservation.
	pub.PublishIntent("tenant-a", "fresh-sb", 8080, "/retry")
	require.Len(t, pub.ch, 1)

	// Expired existing key dropped due to full channel must restore its old timestamp.
	expiredKey := struct{ namespace, sandboxID string }{namespace: "tenant-a", sandboxID: "expired-sb"}
	oldTime := time.Now().Add(-2 * time.Minute)
	pub.lastSent.Store(expiredKey, oldTime)
	pub.PublishIntent("tenant-a", "expired-sb", 8080, "/retry")
	gotTime, ok := pub.lastSent.Load(expiredKey)
	require.True(t, ok)
	require.Equal(t, oldTime, gotTime)

	// Once capacity recovers, both sandboxes must enqueue immediately without waiting MinInterval.
	<-pub.ch
	pub.PublishIntent("tenant-a", "fresh-sb", 8080, "/retry")
	require.Len(t, pub.ch, 1)
	req := <-pub.ch
	require.Equal(t, "fresh-sb", req.sandboxID)

	pub.PublishIntent("tenant-a", "expired-sb", 8080, "/retry")
	require.Len(t, pub.ch, 1)
	req = <-pub.ch
	require.Equal(t, "expired-sb", req.sandboxID)
}
