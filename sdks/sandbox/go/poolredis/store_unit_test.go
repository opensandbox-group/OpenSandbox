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

package poolredis

import (
	"context"
	"errors"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/redis/go-redis/v9"
)

func TestNewRedisPoolStateStore_Validation(t *testing.T) {
	if _, err := NewRedisPoolStateStore(RedisPoolStateStoreConfig{}); err == nil {
		t.Fatal("expected nil Client to fail")
	}

	client := redis.NewClient(&redis.Options{Addr: "localhost:1"})
	defer client.Close()

	store, err := NewRedisPoolStateStore(RedisPoolStateStoreConfig{Client: client})
	if err != nil {
		t.Fatalf("NewRedisPoolStateStore: %v", err)
	}
	if store.keyPrefix != DefaultRedisKeyPrefix {
		t.Fatalf("keyPrefix = %q, want %q", store.keyPrefix, DefaultRedisKeyPrefix)
	}
}

func TestRedisStore_WrapsClientFailures_Offline(t *testing.T) {
	client := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 50 * time.Millisecond,
	})
	defer client.Close()

	store, err := NewRedisPoolStateStore(RedisPoolStateStoreConfig{
		Client:    client,
		KeyPrefix: "opensandbox:test",
	})
	if err != nil {
		t.Fatalf("NewRedisPoolStateStore: %v", err)
	}

	_, err = store.GetMaxIdle(context.Background(), "pool-broken")
	if err == nil {
		t.Fatal("expected error from unreachable Redis client, got nil")
	}
	var storeErr *opensandbox.PoolStateStoreUnavailableError
	if !errors.As(err, &storeErr) {
		t.Fatalf("expected *PoolStateStoreUnavailableError, got %T: %v", err, err)
	}
	if storeErr.Operation != "GetMaxIdle" {
		t.Fatalf("Operation = %q, want GetMaxIdle", storeErr.Operation)
	}

	if err := store.PutIdle(context.Background(), "pool-broken", ""); err == nil {
		t.Fatal("expected blank sandboxID error")
	}
	if err := store.BeginDestroy(context.Background(), "pool-broken", ""); err == nil {
		t.Fatal("expected blank ownerID error")
	}
	if err := store.MarkDestroyed(context.Background(), "pool-broken", "owner", -time.Second); err == nil {
		t.Fatal("expected negative tombstoneTTL error")
	}
}
