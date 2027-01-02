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
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/redis/go-redis/v9"
)

// Lua scripts for atomic Redis operations.
var (
	takeIdleScript = redis.NewScript(`
local redis_time = redis.call('TIME')
local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
local min_remaining_ttl_ms = tonumber(ARGV[1]) or 0
local cutoff_ms = now_ms + min_remaining_ttl_ms
local discarded_alive = {}
while true do
  local sandbox_id = redis.call('LPOP', KEYS[1])
  if not sandbox_id then
    if #discarded_alive == 0 then
      return nil
    end
    return {'', discarded_alive}
  end
  local expires_at = redis.call('HGET', KEYS[2], sandbox_id)
  if expires_at then
    redis.call('HDEL', KEYS[2], sandbox_id)
    local exp = tonumber(expires_at)
    if exp > cutoff_ms then
      return {sandbox_id, discarded_alive}
    end
    if exp > now_ms then
      table.insert(discarded_alive, sandbox_id)
    end
  end
end
`)

	putIdleScript = redis.NewScript(`
local destroy_state = redis.call('GET', KEYS[3])
if destroy_state then
  return -1
end
local raw_ttl = redis.call('GET', KEYS[4])
local ttl_ms = raw_ttl and tonumber(raw_ttl)
if not ttl_ms then
  ttl_ms = tonumber(ARGV[2])
elseif ttl_ms < 1 then
  ttl_ms = 1
end
local redis_time = redis.call('TIME')
local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
local expires_at = now_ms + ttl_ms
local current_expires_at = redis.call('HGET', KEYS[2], ARGV[1])
if current_expires_at and tonumber(current_expires_at) > now_ms then
  return 0
end
if current_expires_at then
  -- Re-activate expired entry: remove from old position and re-add at tail for FIFO
  redis.call('LREM', KEYS[1], 0, ARGV[1])
end
redis.call('RPUSH', KEYS[1], ARGV[1])
redis.call('HSET', KEYS[2], ARGV[1], expires_at)
return 1
`)

	reapExpiredScript = redis.NewScript(`
local redis_time = redis.call('TIME')
local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
local min_remaining_ttl_ms = tonumber(ARGV[1]) or 0
local cutoff_ms = now_ms + min_remaining_ttl_ms
local discarded_alive = {}
local pending = {}
local reap_count = 0
local entries = redis.call('HGETALL', KEYS[2])
for i = 1, #entries, 2 do
  local sandbox_id = entries[i]
  local exp = tonumber(entries[i + 1])
  if exp <= cutoff_ms then
    -- Surface LREM permission and key type errors before deleting more hash fields.
    if reap_count == 0 then
      redis.call('HDEL', KEYS[2], sandbox_id)
      redis.call('LREM', KEYS[1], 0, sandbox_id)
    else
      pending[sandbox_id] = true
    end
    reap_count = reap_count + 1
    if exp > now_ms then
      table.insert(discarded_alive, sandbox_id)
    end
  end
end

local function pop_expired_prefix()
  -- A surviving head rules out a batch without copying the entire queue.
  local head = redis.pcall('LRANGE', KEYS[1], 0, 0)
  if head.err or not pending[head[1]] then
    return false
  end
  -- Check the whole queue: a duplicate after a survivor also needs removal.
  local ids = redis.call('LRANGE', KEYS[1], 0, -1)
  local prefix = 0
  for i, id in ipairs(ids) do
    if pending[id] then
      if i ~= prefix + 1 then
        return false
      end
      prefix = i
    end
  end
  -- LPOP with a count requires Redis 6.2 and may be denied by ACLs.
  return not redis.pcall('LPOP', KEYS[1], prefix).err
end

-- Avoid copying the queue into Lua for small batches.
local popped = reap_count > 16 and pop_expired_prefix()
for id in pairs(pending) do
  redis.call('HDEL', KEYS[2], id)
  if not popped then
    redis.call('LREM', KEYS[1], 0, id)
  end
end
return discarded_alive
`)

	acquireLockScript = redis.NewScript(`
local destroy_state = redis.call('GET', KEYS[2])
if destroy_state then
  return 0
end
local current = redis.call('GET', KEYS[1])
if not current then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
elseif current == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return 1
end
return 0
`)

	renewLockScript = redis.NewScript(`
local destroy_state = redis.call('GET', KEYS[2])
if destroy_state then
  return 0
end
if redis.call('GET', KEYS[1]) == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return 1
end
return 0
`)

	releaseLockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

	removeIdleScript = redis.NewScript(`
redis.call('HDEL', KEYS[2], ARGV[1])
redis.call('LREM', KEYS[1], 0, ARGV[1])
return 1
`)

	snapshotCountersScript = redis.NewScript(`
local redis_time = redis.call('TIME')
local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
local entries = redis.call('HGETALL', KEYS[1])
local count = 0
for i = 1, #entries, 2 do
  local exp = tonumber(entries[i + 1])
  if exp > now_ms then
    count = count + 1
  end
end
return count
`)

	snapshotIdleEntriesScript = redis.NewScript(`
local redis_time = redis.call('TIME')
local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
local ids = redis.call('LRANGE', KEYS[1], 0, -1)
local result = {}
for i = 1, #ids do
  local id = ids[i]
  local exp_str = redis.call('HGET', KEYS[2], id)
  if exp_str then
    local exp = tonumber(exp_str)
    if exp and (exp == 0 or exp >= now_ms) then
      table.insert(result, id)
      table.insert(result, exp_str)
    end
  end
end
return result
`)

	// setFencedValueScript writes a single pool setting, refusing the write when
	// the namespace carries a destroy fence or tombstone.
	setFencedValueScript = redis.NewScript(`
local destroy_state = redis.call('GET', KEYS[2])
if destroy_state then
  return -1
end
redis.call('SET', KEYS[1], ARGV[1])
return 1
`)

	beginDestroyScript = redis.NewScript(`
local destroy_state = redis.call('GET', KEYS[1])
if destroy_state == ARGV[2] then
  return -1
end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], ARGV[3])
return 1
`)

	markDestroyedScript = redis.NewScript(`
local ttl_ms = tonumber(ARGV[3])
if ttl_ms and ttl_ms > 0 then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ttl_ms)
  redis.call('SET', KEYS[2], ARGV[2], 'PX', ttl_ms)
else
  redis.call('SET', KEYS[1], ARGV[1])
  redis.call('SET', KEYS[2], ARGV[2])
end
return 1
`)
)

// DefaultRedisKeyPrefix is the default key prefix for pool state in Redis.
const DefaultRedisKeyPrefix = "opensandbox:pool"

// RedisPoolStateStoreConfig configures the Redis-backed pool state store.
type RedisPoolStateStoreConfig struct {
	Client    redis.UniversalClient
	KeyPrefix string // default: "opensandbox:pool"
}

// RedisPoolStateStore is a Redis-backed implementation of PoolStateStore.
// It uses Lua scripts for atomic compound operations and is safe for use
// across multiple processes coordinating the same pool.
type RedisPoolStateStore struct {
	client    redis.UniversalClient
	keyPrefix string
}

// NewRedisPoolStateStore creates a new RedisPoolStateStore with the given configuration.
// Returns an error if config.Client is nil.
func NewRedisPoolStateStore(config RedisPoolStateStoreConfig) (*RedisPoolStateStore, error) {
	if config.Client == nil {
		return nil, fmt.Errorf("opensandbox: RedisPoolStateStoreConfig.Client must not be nil")
	}
	prefix := config.KeyPrefix
	if prefix == "" {
		prefix = DefaultRedisKeyPrefix
	}
	return &RedisPoolStateStore{
		client:    config.Client,
		keyPrefix: prefix,
	}, nil
}

// TryTakeIdle atomically takes the oldest idle sandbox from the pool.
// Returns empty string if no idle sandbox is available.
func (s *RedisPoolStateStore) TryTakeIdle(ctx context.Context, poolName string) (string, error) {
	result, err := s.runTakeIdle(ctx, poolName, 0)
	if err != nil {
		return "", err
	}
	return result.SandboxID, nil
}

// TryTakeIdleWithMinTTL atomically takes the oldest idle sandbox that has
// at least minRemaining TTL left.
func (s *RedisPoolStateStore) TryTakeIdleWithMinTTL(ctx context.Context, poolName string, minRemaining time.Duration) (*opensandbox.TakeIdleResult, error) {
	if minRemaining <= 0 {
		id, err := s.TryTakeIdle(ctx, poolName)
		if err != nil {
			return nil, err
		}
		return &opensandbox.TakeIdleResult{SandboxID: id}, nil
	}
	return s.runTakeIdle(ctx, poolName, minRemaining.Milliseconds())
}

func (s *RedisPoolStateStore) runTakeIdle(ctx context.Context, poolName string, minTTLMs int64) (*opensandbox.TakeIdleResult, error) {
	keys := []string{s.idleListKey(poolName), s.idleExpiresKey(poolName)}
	argv := []interface{}{strconv.FormatInt(minTTLMs, 10)}

	raw, err := takeIdleScript.Run(ctx, s.client, keys, argv...).Result()
	if err == redis.Nil {
		return &opensandbox.TakeIdleResult{}, nil
	}
	if err != nil {
		return nil, &opensandbox.PoolStateStoreUnavailableError{Operation: "TryTakeIdle", Cause: err}
	}

	return s.decodeTakeIdleResult(raw), nil
}

func (s *RedisPoolStateStore) decodeTakeIdleResult(raw interface{}) *opensandbox.TakeIdleResult {
	if raw == nil {
		return &opensandbox.TakeIdleResult{}
	}

	list, ok := raw.([]interface{})
	if !ok {
		return &opensandbox.TakeIdleResult{}
	}
	if len(list) == 0 {
		return &opensandbox.TakeIdleResult{}
	}

	result := &opensandbox.TakeIdleResult{}

	// First element: sandbox ID (empty string means none taken but discards exist)
	if takenRaw, ok := list[0].(string); ok && takenRaw != "" {
		result.SandboxID = takenRaw
	}

	// Second element: discarded alive list
	if len(list) > 1 {
		if discardedRaw, ok := list[1].([]interface{}); ok {
			for _, d := range discardedRaw {
				if id, ok := d.(string); ok {
					result.DiscardedAliveSandboxIDs = append(result.DiscardedAliveSandboxIDs, id)
				}
			}
		}
	}

	return result
}

// PutIdle adds a sandbox to the idle pool. Idempotent: if already present and not expired, no-op.
func (s *RedisPoolStateStore) PutIdle(ctx context.Context, poolName string, sandboxID string) error {
	if sandboxID == "" {
		return fmt.Errorf("opensandbox: sandboxID must not be blank")
	}

	keys := []string{
		s.idleListKey(poolName),
		s.idleExpiresKey(poolName),
		s.destroyStateKey(poolName),
		s.idleTTLKey(poolName),
	}
	argv := []interface{}{sandboxID, strconv.FormatInt(opensandbox.DefaultIdleTimeout.Milliseconds(), 10)}

	result, err := putIdleScript.Run(ctx, s.client, keys, argv...).Int64()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: "PutIdle", Cause: err}
	}
	return s.destroyedErrorIfFenced(ctx, poolName, result)
}

// RemoveIdle atomically removes a sandbox from the idle pool. Idempotent.
func (s *RedisPoolStateStore) RemoveIdle(ctx context.Context, poolName string, sandboxID string) error {
	if sandboxID == "" {
		return fmt.Errorf("opensandbox: sandboxID must not be blank")
	}
	keys := []string{s.idleListKey(poolName), s.idleExpiresKey(poolName)}
	argv := []interface{}{sandboxID}

	_, err := removeIdleScript.Run(ctx, s.client, keys, argv...).Result()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: "RemoveIdle", Cause: err}
	}
	return nil
}

// TryAcquirePrimaryLock atomically acquires or re-entrantly renews the primary lock.
func (s *RedisPoolStateStore) TryAcquirePrimaryLock(ctx context.Context, poolName string, ownerID string, ttl time.Duration) (bool, error) {
	ttlMs := ttl.Milliseconds()
	if ttlMs < 1 {
		ttlMs = 1
	}
	result, err := acquireLockScript.Run(ctx, s.client,
		[]string{s.PrimaryLockKey(poolName), s.destroyStateKey(poolName)},
		ownerID, strconv.FormatInt(ttlMs, 10)).Int64()
	if err != nil && err != redis.Nil {
		return false, &opensandbox.PoolStateStoreUnavailableError{Operation: "TryAcquirePrimaryLock", Cause: err}
	}
	return result == 1, nil
}

// RenewPrimaryLock extends the primary lock TTL. Only succeeds if caller is the current owner.
func (s *RedisPoolStateStore) RenewPrimaryLock(ctx context.Context, poolName string, ownerID string, ttl time.Duration) (bool, error) {
	ttlMs := ttl.Milliseconds()
	if ttlMs < 1 {
		ttlMs = 1
	}

	keys := []string{s.PrimaryLockKey(poolName), s.destroyStateKey(poolName)}
	argv := []interface{}{ownerID, strconv.FormatInt(ttlMs, 10)}

	result, err := renewLockScript.Run(ctx, s.client, keys, argv...).Int64()
	if err != nil && err != redis.Nil {
		return false, &opensandbox.PoolStateStoreUnavailableError{Operation: "RenewPrimaryLock", Cause: err}
	}
	return result == 1, nil
}

// ReleasePrimaryLock releases the primary lock. Only succeeds if caller is the current owner.
func (s *RedisPoolStateStore) ReleasePrimaryLock(ctx context.Context, poolName string, ownerID string) error {
	keys := []string{s.PrimaryLockKey(poolName)}
	argv := []interface{}{ownerID}

	_, err := releaseLockScript.Run(ctx, s.client, keys, argv...).Result()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: "ReleasePrimaryLock", Cause: err}
	}
	return nil
}

// ReapExpiredIdle removes fully expired idle entries.
func (s *RedisPoolStateStore) ReapExpiredIdle(ctx context.Context, poolName string, _ time.Time) error {
	_, err := s.runReapExpired(ctx, poolName, 0)
	return err
}

// ReapExpiredIdleWithMinTTL removes expired and near-expiry idle entries.
// Returns IDs of entries that were still alive but below the TTL threshold.
func (s *RedisPoolStateStore) ReapExpiredIdleWithMinTTL(ctx context.Context, poolName string, _ time.Time, minRemaining time.Duration) (*opensandbox.ReapResult, error) {
	minMs := minRemaining.Milliseconds()
	if minMs < 0 {
		minMs = 0
	}

	discarded, err := s.runReapExpired(ctx, poolName, minMs)
	if err != nil {
		return nil, err
	}
	return &opensandbox.ReapResult{DiscardedAliveSandboxIDs: discarded}, nil
}

func (s *RedisPoolStateStore) runReapExpired(ctx context.Context, poolName string, minTTLMs int64) ([]string, error) {
	keys := []string{s.idleListKey(poolName), s.idleExpiresKey(poolName)}
	argv := []interface{}{strconv.FormatInt(minTTLMs, 10)}

	raw, err := reapExpiredScript.Run(ctx, s.client, keys, argv...).Result()
	if err != nil && err != redis.Nil {
		return nil, &opensandbox.PoolStateStoreUnavailableError{Operation: "ReapExpiredIdle", Cause: err}
	}

	if raw == nil {
		return nil, nil
	}

	list, ok := raw.([]interface{})
	if !ok {
		return nil, nil
	}

	var discarded []string
	for _, item := range list {
		if id, ok := item.(string); ok {
			discarded = append(discarded, id)
		}
	}
	return discarded, nil
}

// SnapshotCounters returns current pool counters, filtering out expired entries.
// The Lua script always returns an integer (0 when the key doesn't exist),
// so redis.Nil is not expected here.
func (s *RedisPoolStateStore) SnapshotCounters(ctx context.Context, poolName string) (*opensandbox.StoreCounters, error) {
	result, err := snapshotCountersScript.Run(ctx, s.client, []string{s.idleExpiresKey(poolName)}).Int()
	if err != nil {
		return nil, &opensandbox.PoolStateStoreUnavailableError{Operation: "SnapshotCounters", Cause: err}
	}
	return &opensandbox.StoreCounters{IdleCount: result}, nil
}

// SnapshotIdleEntries returns all current idle entries in FIFO order,
// excluding expired entries atomically using Redis server time.
func (s *RedisPoolStateStore) SnapshotIdleEntries(ctx context.Context, poolName string) ([]opensandbox.IdleEntry, error) {
	keys := []string{s.idleListKey(poolName), s.idleExpiresKey(poolName)}
	raw, err := snapshotIdleEntriesScript.Run(ctx, s.client, keys).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, &opensandbox.PoolStateStoreUnavailableError{Operation: "SnapshotIdleEntries", Cause: err}
	}
	items, ok := raw.([]interface{})
	if !ok || len(items) == 0 {
		return nil, nil
	}
	entries := make([]opensandbox.IdleEntry, 0, len(items)/2)
	for i := 0; i+1 < len(items); i += 2 {
		id, okID := items[i].(string)
		expiresStr, okExp := items[i+1].(string)
		if !okID || !okExp {
			continue
		}
		expiresMs, parseErr := strconv.ParseInt(expiresStr, 10, 64)
		if parseErr != nil {
			continue
		}
		entries = append(entries, opensandbox.IdleEntry{
			SandboxID: id,
			ExpiresAt: time.UnixMilli(expiresMs),
		})
	}
	return entries, nil
}

// GetMaxIdle returns the stored maxIdle value for the pool.
func (s *RedisPoolStateStore) GetMaxIdle(ctx context.Context, poolName string) (int, error) {
	val, err := s.client.Get(ctx, s.maxIdleKey(poolName)).Result()
	if err == redis.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, &opensandbox.PoolStateStoreUnavailableError{Operation: "GetMaxIdle", Cause: err}
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return 0, &opensandbox.PoolStateStoreUnavailableError{Operation: "GetMaxIdle", Cause: err}
	}
	return n, nil
}

// SetMaxIdle persists the maxIdle value for the pool.
func (s *RedisPoolStateStore) SetMaxIdle(ctx context.Context, poolName string, maxIdle int) error {
	return s.setFencedValue(ctx, poolName, "SetMaxIdle", s.maxIdleKey(poolName), strconv.Itoa(maxIdle))
}

// SetIdleEntryTTL persists the idle entry TTL for the pool.
func (s *RedisPoolStateStore) SetIdleEntryTTL(ctx context.Context, poolName string, ttl time.Duration) error {
	ms := ttl.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return s.setFencedValue(ctx, poolName, "SetIdleEntryTTL", s.idleTTLKey(poolName), strconv.FormatInt(ms, 10))
}

func (s *RedisPoolStateStore) setFencedValue(ctx context.Context, poolName string, operation string, key string, value string) error {
	keys := []string{key, s.destroyStateKey(poolName)}

	result, err := setFencedValueScript.Run(ctx, s.client, keys, value).Int64()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: operation, Cause: err}
	}
	return s.destroyedErrorIfFenced(ctx, poolName, result)
}

// GetDestroyState returns the destroy state of the pool namespace. An expired
// tombstone has already been dropped by Redis and reads back as ACTIVE.
func (s *RedisPoolStateStore) GetDestroyState(ctx context.Context, poolName string) (opensandbox.PoolDestroyState, error) {
	val, err := s.client.Get(ctx, s.destroyStateKey(poolName)).Result()
	if err == redis.Nil {
		return opensandbox.PoolDestroyStateActive, nil
	}
	if err != nil {
		return opensandbox.PoolDestroyStateActive, &opensandbox.PoolStateStoreUnavailableError{Operation: "GetDestroyState", Cause: err}
	}
	switch val {
	case opensandbox.PoolDestroyStateDestroying.String():
		return opensandbox.PoolDestroyStateDestroying, nil
	case opensandbox.PoolDestroyStateDestroyed.String():
		return opensandbox.PoolDestroyStateDestroyed, nil
	default:
		return opensandbox.PoolDestroyStateActive, nil
	}
}

// BeginDestroy writes the DESTROYING fence. Returns *opensandbox.PoolDestroyedError
// if the namespace already carries a live tombstone.
func (s *RedisPoolStateStore) BeginDestroy(ctx context.Context, poolName string, ownerID string) error {
	if ownerID == "" {
		return fmt.Errorf("opensandbox: ownerID must not be blank")
	}
	keys := []string{s.destroyStateKey(poolName), s.destroyOwnerKey(poolName)}
	argv := []interface{}{
		opensandbox.PoolDestroyStateDestroying.String(),
		opensandbox.PoolDestroyStateDestroyed.String(),
		ownerID,
	}

	result, err := beginDestroyScript.Run(ctx, s.client, keys, argv...).Int64()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: "BeginDestroy", Cause: err}
	}
	if result == -1 {
		return &opensandbox.PoolDestroyedError{PoolName: poolName, State: opensandbox.PoolDestroyStateDestroyed}
	}
	return nil
}

// ClearPoolState deletes the pool's coordination keys, leaving the destroy keys
// in place so the fence survives the cleanup.
func (s *RedisPoolStateStore) ClearPoolState(ctx context.Context, poolName string) error {
	err := s.client.Del(ctx,
		s.idleListKey(poolName),
		s.idleExpiresKey(poolName),
		s.PrimaryLockKey(poolName),
		s.maxIdleKey(poolName),
		s.idleTTLKey(poolName),
	).Err()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: "ClearPoolState", Cause: err}
	}
	return nil
}

// MarkDestroyed writes the DESTROYED tombstone. A zero tombstoneTTL writes a
// tombstone that never expires.
func (s *RedisPoolStateStore) MarkDestroyed(ctx context.Context, poolName string, ownerID string, tombstoneTTL time.Duration) error {
	if ownerID == "" {
		return fmt.Errorf("opensandbox: ownerID must not be blank")
	}
	if tombstoneTTL < 0 {
		return fmt.Errorf("opensandbox: tombstoneTTL must not be negative, got %v", tombstoneTTL)
	}

	// A sub-millisecond TTL would round to zero and be read as "never expires",
	// so clamp it to the smallest expiry Redis can represent.
	ttlMs := tombstoneTTL.Milliseconds()
	if tombstoneTTL > 0 && ttlMs < 1 {
		ttlMs = 1
	}

	keys := []string{s.destroyStateKey(poolName), s.destroyOwnerKey(poolName)}
	argv := []interface{}{
		opensandbox.PoolDestroyStateDestroyed.String(),
		ownerID,
		strconv.FormatInt(ttlMs, 10),
	}

	_, err := markDestroyedScript.Run(ctx, s.client, keys, argv...).Result()
	if err != nil && err != redis.Nil {
		return &opensandbox.PoolStateStoreUnavailableError{Operation: "MarkDestroyed", Cause: err}
	}
	return nil
}

// destroyedErrorIfFenced converts the -1 sentinel returned by the fenced-write
// scripts into a *opensandbox.PoolDestroyedError carrying the observed state.
func (s *RedisPoolStateStore) destroyedErrorIfFenced(ctx context.Context, poolName string, scriptResult int64) error {
	if scriptResult != -1 {
		return nil
	}
	state, err := s.GetDestroyState(ctx, poolName)
	if err != nil {
		// The write was refused; report that rather than the follow-up read failure.
		state = opensandbox.PoolDestroyStateDestroying
	} else if state == opensandbox.PoolDestroyStateActive {
		// A short-lived tombstone expired between the fenced write and GetDestroyState.
		state = opensandbox.PoolDestroyStateDestroyed
	}
	return &opensandbox.PoolDestroyedError{PoolName: poolName, State: state}
}

// Key construction helpers.

func (s *RedisPoolStateStore) poolKey(poolName string, suffix string) string {
	encoded := base64.URLEncoding.WithPadding(base64.NoPadding).EncodeToString([]byte(poolName))
	return s.keyPrefix + ":{" + encoded + "}:" + suffix
}

func (s *RedisPoolStateStore) idleListKey(poolName string) string {
	return s.poolKey(poolName, "idle:list")
}

func (s *RedisPoolStateStore) idleExpiresKey(poolName string) string {
	return s.poolKey(poolName, "idle:expires")
}

// PrimaryLockKey returns the Redis key used for the primary (leader) lock.
func (s *RedisPoolStateStore) PrimaryLockKey(poolName string) string {
	return s.poolKey(poolName, "lock")
}

func (s *RedisPoolStateStore) maxIdleKey(poolName string) string {
	return s.poolKey(poolName, "maxIdle")
}

func (s *RedisPoolStateStore) idleTTLKey(poolName string) string {
	return s.poolKey(poolName, "idleTtlMillis")
}

func (s *RedisPoolStateStore) destroyStateKey(poolName string) string {
	return s.poolKey(poolName, "destroy:state")
}

func (s *RedisPoolStateStore) destroyOwnerKey(poolName string) string {
	return s.poolKey(poolName, "destroy:owner")
}

// Compile-time interface check.
var _ opensandbox.PoolStateStore = (*RedisPoolStateStore)(nil)
