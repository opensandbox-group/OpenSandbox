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

import com.alibaba.opensandbox.sandbox.Sandbox;
import com.alibaba.opensandbox.sandbox.SandboxManager;
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolEmptyException;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.RunCommandRequest;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSandboxInfos;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxFilter;
import com.alibaba.opensandbox.sandbox.domain.pool.AcquirePolicy;
import com.alibaba.opensandbox.sandbox.domain.pool.PoolCreationSpec;
import com.alibaba.opensandbox.sandbox.domain.pool.PoolState;
import com.alibaba.opensandbox.sandbox.infrastructure.pool.InMemoryPoolStateStore;
import com.alibaba.opensandbox.sandbox.pool.SandboxPool;
import java.time.Duration;
import java.util.List;
import java.util.Map;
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

/**
 * Real-container smoke test for single-node Java/Kotlin SandboxPool. Exhaustive state-machine and
 * failure-injection coverage runs in sdks/sandbox/kotlin unit tests.
 */
@Tag("e2e")
@DisplayName("SandboxPool E2E Smoke Test (Single-Node)")
public class SandboxPoolSingleNodeE2ETest extends BaseE2ETest {

    private SandboxPool pool;
    private SandboxManager sandboxManager;
    private String tag;
    private final List<Sandbox> borrowed = new CopyOnWriteArrayList<>();

    @BeforeEach
    void setup() {
        tag = "e2e-pool-" + UUID.randomUUID().toString().substring(0, 8);
        sandboxManager = SandboxManager.builder().connectionConfig(sharedConnectionConfig).build();

        PoolCreationSpec creationSpec =
                PoolCreationSpec.builder()
                        .image(getSandboxImage())
                        .entrypoint(List.of("tail -f /dev/null"))
                        .metadata(Map.of("tag", tag, "suite", "sandbox-pool-e2e"))
                        .env(
                                Map.of(
                                        "E2E_TEST",
                                        "true",
                                        "EXECD_API_GRACE_SHUTDOWN",
                                        "3s",
                                        "EXECD_JUPYTER_IDLE_POLL_INTERVAL",
                                        "1s"))
                        .build();
        pool =
                SandboxPool.builder()
                        .poolName("pool-" + tag)
                        .ownerId("owner-" + tag)
                        .maxIdle(1)
                        .warmupConcurrency(1)
                        .stateStore(new InMemoryPoolStateStore())
                        .connectionConfig(sharedConnectionConfig)
                        .creationSpec(creationSpec)
                        .drainTimeout(Duration.ofMillis(200))
                        .build();
        pool.start();
    }

    @AfterEach
    void teardown() {
        for (Sandbox sandbox : borrowed) {
            killAndCloseQuietly(sandbox);
        }
        borrowed.clear();

        if (pool != null) {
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

        cleanupTaggedSandboxes();

        if (sandboxManager != null) {
            try {
                sandboxManager.close();
            } catch (Exception ignored) {
            }
        }
    }

    @Test
    @DisplayName("warmup + acquire(FAIL_FAST) + resize(0) + DIRECT_CREATE fallback")
    @Timeout(value = 4, unit = TimeUnit.MINUTES)
    void testWarmupAcquireResizeAndDirectCreateFallback() throws InterruptedException {
        eventually(
                "pool becomes healthy with warm idle",
                Duration.ofMinutes(2),
                Duration.ofSeconds(1),
                () ->
                        pool.snapshot().getState() == PoolState.HEALTHY
                                && pool.snapshot().getIdleCount() >= 1);

        Sandbox sandbox = pool.acquire(Duration.ofMinutes(5), AcquirePolicy.FAIL_FAST);
        borrowed.add(sandbox);
        assertTrue(sandbox.isHealthy(), "acquired sandbox should be healthy");

        Execution result =
                sandbox.commands()
                        .run(RunCommandRequest.builder().command("echo pool-basic-ok").build());
        assertNull(result.getError());
        assertEquals("pool-basic-ok\n", result.getLogs().getStdout().get(0).getText());

        pool.resize(0);
        pool.releaseAllIdle();
        eventually(
                "idle is drained",
                Duration.ofSeconds(30),
                Duration.ofSeconds(1),
                () -> pool.snapshot().getIdleCount() == 0);

        assertThrows(
                PoolEmptyException.class,
                () -> pool.acquire(Duration.ofMinutes(5), AcquirePolicy.FAIL_FAST));

        Sandbox direct = pool.acquire(Duration.ofMinutes(5), AcquirePolicy.DIRECT_CREATE);
        borrowed.add(direct);
        assertTrue(direct.isHealthy(), "direct-created sandbox should be healthy");
    }

    private void cleanupTaggedSandboxes() {
        if (sandboxManager == null || tag == null) {
            return;
        }
        try {
            PagedSandboxInfos infos =
                    sandboxManager.listSandboxInfos(
                            SandboxFilter.builder()
                                    .metadata(Map.of("tag", tag))
                                    .pageSize(20)
                                    .build());
            infos.getSandboxInfos()
                    .forEach(
                            info -> {
                                try {
                                    sandboxManager.killSandbox(info.getId());
                                } catch (Exception ignored) {
                                }
                            });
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
