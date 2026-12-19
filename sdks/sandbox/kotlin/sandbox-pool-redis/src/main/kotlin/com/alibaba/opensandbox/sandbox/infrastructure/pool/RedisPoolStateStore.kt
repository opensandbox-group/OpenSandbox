/*
 * Copyright 2025 The OpenSandbox Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package com.alibaba.opensandbox.sandbox.infrastructure.pool

import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolDestroyedException
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolStateStoreUnavailableException
import com.alibaba.opensandbox.sandbox.domain.pool.IdleEntry
import com.alibaba.opensandbox.sandbox.domain.pool.PoolDestroyState
import com.alibaba.opensandbox.sandbox.domain.pool.PoolStateStore
import com.alibaba.opensandbox.sandbox.domain.pool.StoreCounters
import com.alibaba.opensandbox.sandbox.domain.pool.TakeIdleResult
import redis.clients.jedis.UnifiedJedis
import java.time.Duration
import java.time.Instant
import java.util.Base64

/**
 * Redis-backed [PoolStateStore] for coordinating a sandbox pool across processes.
 *
 * State is namespaced by pool name:
 * - idle list: FIFO sandbox IDs
 * - idle expires hash: sandboxId -> expiresAt epoch millis
 * - primary lock: ownerId with Redis key TTL
 * - max idle: cluster-wide target written by [com.alibaba.opensandbox.sandbox.pool.SandboxPool.resize]
 *
 * Compound operations use Lua scripts so take, put, and owner-checked lock updates are atomic.
 *
 * This store intentionally does not create, configure, or close the Redis client. Callers own
 * the lifecycle and may pass any standalone or pooled Jedis [UnifiedJedis] implementation; Redis
 * Cluster and Sentinel deployments are not supported (see the module README). The provided client
 * must be safe for concurrent use because pool acquire, reconcile, resize, snapshot, and release
 * operations may call the store from different threads. [redis.clients.jedis.JedisPooled] is the
 * recommended client type. Do not share a single non-pooled Jedis connection across pool threads.
 */
class RedisPoolStateStore
    @JvmOverloads
    constructor(
        private val redis: UnifiedJedis,
        private val keyPrefix: String = DEFAULT_KEY_PREFIX,
    ) : PoolStateStore {
        private val defaultIdleTtl: Duration = Duration.ofHours(24)

        override fun tryTakeIdle(poolName: String): String? =
            execute("tryTakeIdle", poolName) {
                val result =
                    redis.eval(
                        TAKE_IDLE_SCRIPT,
                        listOf(idleListKey(poolName), idleExpiresKey(poolName)),
                        listOf("0"),
                    )
                decodeTakeIdleResult(result).sandboxId
            }

        override fun tryTakeIdle(
            poolName: String,
            minRemainingTtl: Duration,
        ): TakeIdleResult {
            if (minRemainingTtl.isNegative || minRemainingTtl.isZero) {
                return TakeIdleResult.of(tryTakeIdle(poolName))
            }
            val minRemainingTtlMs = minRemainingTtl.toMillis().coerceAtLeast(0).toString()
            return execute("tryTakeIdle", poolName) {
                val result =
                    redis.eval(
                        TAKE_IDLE_SCRIPT,
                        listOf(idleListKey(poolName), idleExpiresKey(poolName)),
                        listOf(minRemainingTtlMs),
                    )
                decodeTakeIdleResult(result)
            }
        }

        /**
         * Decodes the Lua return value into [TakeIdleResult]. The script returns either nil (empty
         * pool with no discarded entries) or a two-element array whose first slot holds the taken
         * sandbox id (or an empty string when no entry satisfied the threshold but discarded-alive
         * ids still need to be reported) and whose second slot holds the discarded-alive list.
         * The empty-string sentinel is needed because Redis cannot return a nil literal inside an
         * array reliably across clients.
         */
        @Suppress("UNCHECKED_CAST")
        private fun decodeTakeIdleResult(result: Any?): TakeIdleResult {
            if (result == null) return TakeIdleResult.EMPTY
            val list = result as? List<Any?> ?: return TakeIdleResult.of(result as? String)
            if (list.isEmpty()) return TakeIdleResult.EMPTY
            val takenRaw = list[0] as? String
            val taken = takenRaw?.takeIf { it.isNotEmpty() }
            val discarded = (list.getOrNull(1) as? List<Any?>)?.mapNotNull { it as? String } ?: emptyList()
            return TakeIdleResult(sandboxId = taken, discardedAliveSandboxIds = discarded)
        }

        override fun putIdle(
            poolName: String,
            sandboxId: String,
        ) {
            require(sandboxId.isNotBlank()) { "sandboxId must not be blank" }
            execute("putIdle", poolName) {
                val defaultIdleTtlMillis = defaultIdleTtl.toMillis().coerceAtLeast(1).toString()
                evalFencedWrite(
                    operation = "putIdle",
                    poolName = poolName,
                    script = PUT_IDLE_SCRIPT,
                    keys =
                        listOf(
                            idleListKey(poolName),
                            idleExpiresKey(poolName),
                            destroyStateKey(poolName),
                            idleTtlKey(poolName),
                        ),
                    args = listOf(sandboxId, defaultIdleTtlMillis),
                )
            }
        }

        override fun removeIdle(
            poolName: String,
            sandboxId: String,
        ) {
            execute("removeIdle", poolName) {
                redis.eval(
                    REMOVE_IDLE_SCRIPT,
                    listOf(idleListKey(poolName), idleExpiresKey(poolName)),
                    listOf(sandboxId),
                )
            }
        }

        override fun tryAcquirePrimaryLock(
            poolName: String,
            ownerId: String,
            ttl: Duration,
        ): Boolean {
            validateOwnerAndTtl(ownerId, ttl)
            return execute("tryAcquirePrimaryLock", poolName) {
                val ttlMillis = ttl.toMillis().coerceAtLeast(1)
                val result =
                    redis.eval(
                        ACQUIRE_LOCK_SCRIPT,
                        listOf(primaryLockKey(poolName), destroyStateKey(poolName)),
                        listOf(ownerId, ttlMillis.toString()),
                    )
                result == 1L
            }
        }

        override fun renewPrimaryLock(
            poolName: String,
            ownerId: String,
            ttl: Duration,
        ): Boolean {
            validateOwnerAndTtl(ownerId, ttl)
            return execute("renewPrimaryLock", poolName) {
                val result =
                    redis.eval(
                        RENEW_LOCK_SCRIPT,
                        listOf(primaryLockKey(poolName), destroyStateKey(poolName)),
                        listOf(ownerId, ttl.toMillis().coerceAtLeast(1).toString()),
                    )
                result == 1L
            }
        }

        override fun releasePrimaryLock(
            poolName: String,
            ownerId: String,
        ) {
            execute("releasePrimaryLock", poolName) {
                redis.eval(RELEASE_LOCK_SCRIPT, listOf(primaryLockKey(poolName)), listOf(ownerId))
            }
        }

        override fun reapExpiredIdle(
            poolName: String,
            now: Instant,
        ) {
            reapIdle(poolName, "0")
        }

        override fun reapExpiredIdle(
            poolName: String,
            now: Instant,
            minRemainingTtl: Duration,
        ): List<String> {
            if (minRemainingTtl.isNegative || minRemainingTtl.isZero) {
                reapIdle(poolName, "0")
                return emptyList()
            }
            return reapIdle(poolName, minRemainingTtl.toMillis().coerceAtLeast(0).toString())
        }

        @Suppress("UNCHECKED_CAST")
        private fun reapIdle(
            poolName: String,
            minRemainingTtlMs: String,
        ): List<String> =
            execute("reapExpiredIdle", poolName) {
                val result =
                    redis.eval(
                        REAP_EXPIRED_SCRIPT,
                        listOf(idleListKey(poolName), idleExpiresKey(poolName)),
                        listOf(minRemainingTtlMs),
                    )
                (result as? List<Any?>)?.mapNotNull { it as? String } ?: emptyList()
            }

        override fun snapshotCounters(poolName: String): StoreCounters =
            execute("snapshotCounters", poolName) {
                StoreCounters(redis.hlen(idleExpiresKey(poolName)).toInt())
            }

        @Suppress("UNCHECKED_CAST")
        override fun snapshotIdleEntries(poolName: String): List<IdleEntry> =
            execute("snapshotIdleEntries", poolName) {
                val raw =
                    redis.eval(
                        SNAPSHOT_IDLE_SCRIPT,
                        listOf(idleListKey(poolName), idleExpiresKey(poolName)),
                        emptyList(),
                    ) as? List<Any?> ?: emptyList()
                val entries = ArrayList<IdleEntry>(raw.size / 2)
                var i = 0
                while (i + 1 < raw.size) {
                    val sandboxId = raw[i] as? String
                    val expiresAtMillis = (raw[i + 1] as? String)?.toLongOrNull()
                    if (sandboxId != null && expiresAtMillis != null) {
                        entries.add(IdleEntry(sandboxId, Instant.ofEpochMilli(expiresAtMillis)))
                    }
                    i += 2
                }
                entries
            }

        override fun getMaxIdle(poolName: String): Int? =
            execute("getMaxIdle", poolName) {
                redis.get(maxIdleKey(poolName))?.toIntOrNull()
            }

        override fun setMaxIdle(
            poolName: String,
            maxIdle: Int,
        ) {
            require(maxIdle >= 0) { "maxIdle must be >= 0" }
            execute("setMaxIdle", poolName) {
                evalFencedWrite(
                    operation = "setMaxIdle",
                    poolName = poolName,
                    script = SET_VALUE_SCRIPT,
                    keys = listOf(maxIdleKey(poolName), destroyStateKey(poolName)),
                    args = listOf(maxIdle.toString()),
                )
            }
        }

        override fun setIdleEntryTtl(
            poolName: String,
            idleTtl: Duration,
        ) {
            require(!idleTtl.isNegative && !idleTtl.isZero) { "idleTtl must be positive" }
            execute("setIdleEntryTtl", poolName) {
                evalFencedWrite(
                    operation = "setIdleEntryTtl",
                    poolName = poolName,
                    script = SET_VALUE_SCRIPT,
                    keys = listOf(idleTtlKey(poolName), destroyStateKey(poolName)),
                    args = listOf(idleTtl.toMillis().coerceAtLeast(1).toString()),
                )
            }
        }

        override fun getDestroyState(poolName: String): PoolDestroyState =
            execute("getDestroyState", poolName) {
                when (redis.get(destroyStateKey(poolName))) {
                    PoolDestroyState.DESTROYING.name -> PoolDestroyState.DESTROYING
                    PoolDestroyState.DESTROYED.name -> PoolDestroyState.DESTROYED
                    else -> PoolDestroyState.ACTIVE
                }
            }

        override fun beginDestroy(
            poolName: String,
            ownerId: String,
        ) {
            require(ownerId.isNotBlank()) { "ownerId must not be blank" }
            execute("beginDestroy", poolName) {
                val result =
                    redis.eval(
                        BEGIN_DESTROY_SCRIPT,
                        listOf(destroyStateKey(poolName), destroyOwnerKey(poolName)),
                        listOf(PoolDestroyState.DESTROYING.name, PoolDestroyState.DESTROYED.name, ownerId),
                    )
                if (result == FENCED_WRITE_REJECTED) {
                    throw PoolDestroyedException("Pool namespace is already DESTROYED: poolName=$poolName")
                }
            }
        }

        override fun clearPoolState(poolName: String) {
            execute("clearPoolState", poolName) {
                redis.del(
                    idleListKey(poolName),
                    idleExpiresKey(poolName),
                    primaryLockKey(poolName),
                    maxIdleKey(poolName),
                    idleTtlKey(poolName),
                )
            }
        }

        override fun markDestroyed(
            poolName: String,
            ownerId: String,
            tombstoneTtl: Duration?,
        ) {
            require(ownerId.isNotBlank()) { "ownerId must not be blank" }
            val ttlMillisArg =
                if (tombstoneTtl == null) {
                    "0"
                } else {
                    require(!tombstoneTtl.isNegative && !tombstoneTtl.isZero) {
                        "tombstoneTtl must be positive"
                    }
                    tombstoneTtl.toMillis().coerceAtLeast(1).toString()
                }
            execute("markDestroyed", poolName) {
                redis.eval(
                    MARK_DESTROYED_SCRIPT,
                    listOf(destroyStateKey(poolName), destroyOwnerKey(poolName)),
                    listOf(PoolDestroyState.DESTROYED.name, ownerId, ttlMillisArg),
                )
            }
        }

        private fun validateOwnerAndTtl(
            ownerId: String,
            ttl: Duration,
        ) {
            require(ownerId.isNotBlank()) { "ownerId must not be blank" }
            require(!ttl.isNegative && !ttl.isZero) { "ttl must be positive" }
        }

        private fun idleListKey(poolName: String): String = poolKey(poolName, "idle:list")

        private fun idleExpiresKey(poolName: String): String = poolKey(poolName, "idle:expires")

        private fun primaryLockKey(poolName: String): String = poolKey(poolName, "lock")

        private fun maxIdleKey(poolName: String): String = poolKey(poolName, "maxIdle")

        private fun idleTtlKey(poolName: String): String = poolKey(poolName, "idleTtlMillis")

        private fun destroyStateKey(poolName: String): String = poolKey(poolName, "destroy:state")

        private fun destroyOwnerKey(poolName: String): String = poolKey(poolName, "destroy:owner")

        private fun poolKey(
            poolName: String,
            suffix: String,
        ): String {
            require(poolName.isNotBlank()) { "poolName must not be blank" }
            val hashTag = Base64.getUrlEncoder().withoutPadding().encodeToString(poolName.toByteArray(Charsets.UTF_8))
            return "$keyPrefix:{$hashTag}:$suffix"
        }

        private fun <T> execute(
            operation: String,
            poolName: String,
            block: () -> T,
        ): T {
            return try {
                block()
            } catch (e: IllegalArgumentException) {
                throw e
            } catch (e: PoolDestroyedException) {
                throw e
            } catch (e: Exception) {
                throw PoolStateStoreUnavailableException(
                    message = "Redis pool state store operation failed: operation=$operation poolName=$poolName",
                    cause = e,
                )
            }
        }

        private fun evalFencedWrite(
            operation: String,
            poolName: String,
            script: String,
            keys: List<String>,
            args: List<String>,
        ): Any? {
            val result = redis.eval(script, keys, args)
            if (result == FENCED_WRITE_REJECTED) {
                val state = getDestroyState(poolName)
                val effectiveState = if (state == PoolDestroyState.ACTIVE) PoolDestroyState.DESTROYED else state
                throw PoolDestroyedException("Pool namespace is $effectiveState: poolName=$poolName")
            }
            return result
        }

        companion object {
            const val DEFAULT_KEY_PREFIX = "opensandbox:pool"
            private const val FENCED_WRITE_REJECTED = -1L

            private const val TAKE_IDLE_SCRIPT =
                """
            local redis_time = redis.call('TIME')
            local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
            local min_remaining_ttl_ms = tonumber(ARGV[1]) or 0
            local cutoff_ms = now_ms + min_remaining_ttl_ms
            -- Drop empty entries straight to nil so clients see the empty-pool case clearly.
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
                -- Below threshold. Surface alive entries so the caller can kill them; drop
                -- already-expired ones silently — the server has reaped them.
                if exp > now_ms then
                  table.insert(discarded_alive, sandbox_id)
                end
              end
            end
            """

            private const val PUT_IDLE_SCRIPT =
                """
            local destroy_state = redis.call('GET', KEYS[3])
            if destroy_state then
              return -1
            end
            local redis_time = redis.call('TIME')
            local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
            local configured_ttl = tonumber(redis.call('GET', KEYS[4]))
            local ttl_ms = (configured_ttl and configured_ttl > 0) and configured_ttl or tonumber(ARGV[2])
            local expires_at = now_ms + ttl_ms
            local current_expires_at = redis.call('HGET', KEYS[2], ARGV[1])
            if current_expires_at and tonumber(current_expires_at) > now_ms then
              return 0
            end
            if current_expires_at then
              redis.call('LREM', KEYS[1], 0, ARGV[1])
            end
            redis.call('RPUSH', KEYS[1], ARGV[1])
            redis.call('HSET', KEYS[2], ARGV[1], expires_at)
            return 1
            """

            private const val REMOVE_IDLE_SCRIPT =
                """
            redis.call('HDEL', KEYS[2], ARGV[1])
            redis.call('LREM', KEYS[1], 0, ARGV[1])
            return 1
            """

            private const val SNAPSHOT_IDLE_SCRIPT =
                """
            local redis_time = redis.call('TIME')
            local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
            local ids = redis.call('LRANGE', KEYS[1], 0, -1)
            local out = {}
            for i = 1, #ids do
              local id = ids[i]
              local exp = redis.call('HGET', KEYS[2], id)
              if exp and tonumber(exp) > now_ms then
                table.insert(out, id)
                table.insert(out, exp)
              end
            end
            return out
            """

            private const val MARK_DESTROYED_SCRIPT =
                """
            local ttl_ms = tonumber(ARGV[3]) or 0
            if ttl_ms > 0 then
              redis.call('SET', KEYS[1], ARGV[1], 'PX', ttl_ms)
              redis.call('SET', KEYS[2], ARGV[2], 'PX', ttl_ms)
            else
              redis.call('SET', KEYS[1], ARGV[1])
              redis.call('SET', KEYS[2], ARGV[2])
            end
            return 1
            """

            private const val ACQUIRE_LOCK_SCRIPT =
                """
            local destroy_state = redis.call('GET', KEYS[2])
            if destroy_state then
              return 0
            end
            if redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
              return 1
            end
            if redis.call('GET', KEYS[1]) == ARGV[1] then
              redis.call('PEXPIRE', KEYS[1], ARGV[2])
              return 1
            end
            return 0
            """

            private const val RENEW_LOCK_SCRIPT =
                """
            local destroy_state = redis.call('GET', KEYS[2])
            if destroy_state then
              return 0
            end
            if redis.call('GET', KEYS[1]) == ARGV[1] then
              redis.call('PEXPIRE', KEYS[1], ARGV[2])
              return 1
            end
            return 0
            """

            private const val SET_VALUE_SCRIPT =
                """
            local destroy_state = redis.call('GET', KEYS[2])
            if destroy_state then
              return -1
            end
            redis.call('SET', KEYS[1], ARGV[1])
            return 1
            """

            private const val BEGIN_DESTROY_SCRIPT =
                """
            local destroy_state = redis.call('GET', KEYS[1])
            if destroy_state == ARGV[2] then
              return -1
            end
            redis.call('SET', KEYS[1], ARGV[1])
            redis.call('SET', KEYS[2], ARGV[3])
            return 1
            """

            private const val RELEASE_LOCK_SCRIPT =
                """
            if redis.call('GET', KEYS[1]) == ARGV[1] then
              return redis.call('DEL', KEYS[1])
            end
            return 0
            """

            private const val REAP_EXPIRED_SCRIPT =
                """
            local redis_time = redis.call('TIME')
            local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
            local min_remaining_ttl_ms = tonumber(ARGV[1]) or 0
            local cutoff_ms = now_ms + min_remaining_ttl_ms
            local discarded_alive = {}
            local entries = redis.call('HGETALL', KEYS[2])
            for i = 1, #entries, 2 do
              local sandbox_id = entries[i]
              local exp = tonumber(entries[i + 1])
              if exp <= cutoff_ms then
                redis.call('HDEL', KEYS[2], sandbox_id)
                redis.call('LREM', KEYS[1], 0, sandbox_id)
                if exp > now_ms then
                  table.insert(discarded_alive, sandbox_id)
                end
              end
            end
            return discarded_alive
            """
        }
    }
