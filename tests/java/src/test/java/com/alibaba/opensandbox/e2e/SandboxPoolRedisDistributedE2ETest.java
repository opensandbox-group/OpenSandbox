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

package com.alibaba.opensandbox.e2e;

import static org.junit.jupiter.api.Assertions.*;
import static org.junit.jupiter.api.Assumptions.assumeTrue;

import com.alibaba.opensandbox.sandbox.Sandbox;
import com.alibaba.opensandbox.sandbox.SandboxManager;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.RunCommandRequest;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSandboxInfos;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxFilter;
import com.alibaba.opensandbox.sandbox.domain.pool.AcquirePolicy;
import com.alibaba.opensandbox.sandbox.domain.pool.PoolCreationSpec;
import com.alibaba.opensandbox.sandbox.infrastructure.pool.RedisPoolStateStore;
import com.alibaba.opensandbox.sandbox.pool.SandboxPool;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.TimeUnit;
import java.util.function.BooleanSupplier;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.DisplayName;
import org.junit.jupiter.api.Tag;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;
import redis.clients.jedis.JedisPooled;

/**
 * Real-container smoke test for Redis-backed Java/Kotlin SandboxPool. Exhaustive distributed lock
 * and store state-machine tests run in sdks/sandbox/kotlin/sandbox-pool-redis.
 */
@Tag("e2e")
@DisplayName("SandboxPool E2E Smoke Test (Redis Distributed)")
public class SandboxPoolRedisDistributedE2ETest extends BaseE2ETest {
    private static final Duration PRIMARY_LOCK_TTL = Duration.ofSeconds(4);
    private static final Duration DRAIN_TIMEOUT = Duration.ofMillis(200);
    private static final Duration AWAIT_TIMEOUT = Duration.ofMinutes(2);

    private final List<SandboxPool> pools = new ArrayList<>();
    private final List<Sandbox> borrowed = new CopyOnWriteArrayList<>();

    private JedisPooled redis;
    private SandboxManager sandboxManager;
    private String keyPrefix;
    private String tag;

    @BeforeEach
    void setupRedis() {
        String redisUrl = System.getenv("OPENSANDBOX_TEST_REDIS_URL");
        assumeTrue(
                redisUrl != null && !redisUrl.isBlank(),
                "Set OPENSANDBOX_TEST_REDIS_URL to run Redis-backed pool E2E tests");
        redis = new JedisPooled(redisUrl);
        keyPrefix = "opensandbox:e2e:" + UUID.randomUUID();
    }

    @AfterEach
    void teardown() {
        for (Sandbox sandbox : borrowed) {
            killAndCloseQuietly(sandbox);
        }
        borrowed.clear();

        for (SandboxPool pool : pools) {
            try {
                pool.resize(0);
            } catch (Exception ignored) {
            }
            try {
                pool.releaseAllIdle();
            } catch (Exception ignored) {
            }
            try {
                pool.shutdown(false);
            } catch (Exception ignored) {
            }
        }
        pools.clear();

        if (sandboxManager != null && tag != null) {
            cleanupTaggedSandboxes(tag);
        }
        if (sandboxManager != null) {
            try {
                sandboxManager.close();
            } catch (Exception ignored) {
            }
        }
        if (redis != null) {
            cleanupRedisKeys();
            try {
                redis.close();
            } catch (Exception ignored) {
            }
        }
    }

    @Test
    @DisplayName("Redis store supports cross-node acquire and shared resize drain")
    @Timeout(value = 5, unit = TimeUnit.MINUTES)
    void testCrossNodeAcquireAndSharedResizeDrain() throws Exception {
        tag = "e2e-redis-pool-" + UUID.randomUUID().toString().substring(0, 8);
        String poolName = "redis-pool-" + tag;
        sandboxManager = SandboxManager.builder().connectionConfig(sharedConnectionConfig).build();

        RedisPoolStateStore storeA = new RedisPoolStateStore(redis, keyPrefix);
        RedisPoolStateStore storeB = new RedisPoolStateStore(redis, keyPrefix);
        SandboxPool poolA = createPool(poolName, "owner-a-" + tag, storeA, 1);
        SandboxPool poolB = createPool(poolName, "owner-b-" + tag, storeB, 1);
        pools.add(poolA);
        pools.add(poolB);

        poolA.start();
        poolB.start();

        eventually(
                "Redis-backed distributed pool warmed idle",
                AWAIT_TIMEOUT,
                Duration.ofSeconds(1),
                () -> poolA.snapshot().getIdleCount() >= 1);

        Sandbox sandbox = poolB.acquire(Duration.ofMinutes(5), AcquirePolicy.FAIL_FAST);
        borrowed.add(sandbox);
        assertTrue(sandbox.isHealthy(), "cross-node acquire should return a healthy sandbox");
        Execution execution =
                sandbox.commands()
                        .run(RunCommandRequest.builder().command("echo redis-dist-ok").build());
        assertNull(execution.getError());

        poolB.resize(0);
        eventually(
                "Redis-backed idle drains after resize(0)",
                Duration.ofSeconds(45),
                Duration.ofSeconds(1),
                () -> poolA.snapshot().getIdleCount() == 0);
    }

    private SandboxPool createPool(
            String poolName, String ownerId, RedisPoolStateStore store, int maxIdle) {
        PoolCreationSpec creationSpec =
                PoolCreationSpec.builder()
                        .image(getSandboxImage())
                        .entrypoint(List.of("tail -f /dev/null"))
                        .metadata(Map.of("tag", tag, "suite", "sandbox-pool-redis-e2e"))
                        .env(
                                Map.of(
                                        "E2E_TEST",
                                        "true",
                                        "EXECD_API_GRACE_SHUTDOWN",
                                        "3s",
                                        "EXECD_JUPYTER_IDLE_POLL_INTERVAL",
                                        "1s"))
                        .build();
        return SandboxPool.builder()
                .poolName(poolName)
                .ownerId(ownerId)
                .maxIdle(maxIdle)
                .warmupConcurrency(1)
                .stateStore(store)
                .connectionConfig(sharedConnectionConfig)
                .creationSpec(creationSpec)
                .primaryLockTtl(PRIMARY_LOCK_TTL)
                .drainTimeout(DRAIN_TIMEOUT)
                .build();
    }

    private void cleanupTaggedSandboxes(String cleanupTag) {
        for (int i = 0; i < 5; i++) {
            try {
                PagedSandboxInfos infos =
                        sandboxManager.listSandboxInfos(
                                SandboxFilter.builder()
                                        .metadata(Map.of("tag", cleanupTag))
                                        .pageSize(50)
                                        .build());
                if (infos.getSandboxInfos().isEmpty()) {
                    return;
                }
                infos.getSandboxInfos()
                        .forEach(
                                info -> {
                                    try {
                                        sandboxManager.killSandbox(info.getId());
                                    } catch (Exception ignored) {
                                    }
                                });
            } catch (Exception ignored) {
                return;
            }
        }
    }

    private void cleanupRedisKeys() {
        if (keyPrefix == null) {
            return;
        }
        try {
            Set<String> keys = redis.keys(keyPrefix + "*");
            if (!keys.isEmpty()) {
                redis.del(keys.toArray(String[]::new));
            }
        } catch (Exception ignored) {
        }
    }

    private void eventually(
            String description, Duration timeout, Duration interval, BooleanSupplier condition)
            throws InterruptedException {
        long deadline = System.currentTimeMillis() + timeout.toMillis();
        Throwable lastError = null;
        while (System.currentTimeMillis() < deadline) {
            try {
                if (condition.getAsBoolean()) {
                    return;
                }
            } catch (Throwable t) {
                lastError = t;
            }
            Thread.sleep(interval.toMillis());
        }
        if (lastError != null) {
            fail("Timed out waiting for " + description + ": " + lastError.getMessage());
        }
        fail("Timed out waiting for " + description);
    }

    private static void killAndCloseQuietly(Sandbox sandbox) {
        if (sandbox == null) {
            return;
        }
        try {
            sandbox.kill();
        } catch (Exception ignored) {
        }
        try {
            sandbox.close();
        } catch (Exception ignored) {
        }
    }
}
