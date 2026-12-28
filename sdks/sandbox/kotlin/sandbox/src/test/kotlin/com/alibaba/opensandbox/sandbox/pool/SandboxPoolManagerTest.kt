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

package com.alibaba.opensandbox.sandbox.pool

import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolDestroyIncompleteException
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolDestroyedException
import com.alibaba.opensandbox.sandbox.domain.pool.PoolCreationSpec
import com.alibaba.opensandbox.sandbox.domain.pool.PoolDestroyOptions
import com.alibaba.opensandbox.sandbox.domain.pool.PoolDestroyState
import com.alibaba.opensandbox.sandbox.domain.pool.PoolStateStore
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyContext
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyReason
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxKillOutcome
import com.alibaba.opensandbox.sandbox.infrastructure.pool.InMemoryPoolStateStore
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.time.Duration
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit

class SandboxPoolManagerTest {
    @Test
    fun `destroy reports the deletion result after draining an idle sandbox`() {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setResponseCode(204))
            val store = InMemoryPoolStateStore()
            store.putIdle("pool", "idle")
            val events = LinkedBlockingQueue<PooledSandboxDestroyContext>()
            val releaseCallback = CountDownLatch(1)
            val manager =
                SandboxPoolManager.builder()
                    .stateStore(store)
                    .connectionConfig(ConnectionConfig.builder().domain("${server.hostName}:${server.port}").protocol("http").build())
                    .ownerId("manager")
                    .sandboxDestroyer {
                        events.add(it)
                        releaseCallback.await(10, TimeUnit.SECONDS)
                    }
                    .build()

            val caller = Executors.newSingleThreadExecutor()
            try {
                val destruction = caller.submit<Int> { manager.destroy("pool").killedIdleCount }
                assertEquals(1, destruction.get(5, TimeUnit.SECONDS))
                assertEquals("DELETE", server.takeRequest(5, TimeUnit.SECONDS)?.method)
                assertEquals(
                    PooledSandboxDestroyContext(
                        "pool",
                        "manager",
                        "idle",
                        PooledSandboxDestroyReason.POOL_DESTROY,
                        PooledSandboxKillOutcome.KILLED,
                    ),
                    events.poll(5, TimeUnit.SECONDS),
                )
                assertFalse(manager.awaitSandboxDestroyerCallbacks(Duration.ofMillis(10)))
                val waiting = caller.submit<Boolean> { manager.awaitSandboxDestroyerCallbacks(Duration.ofSeconds(5)) }
                releaseCallback.countDown()
                assertTrue(waiting.get(5, TimeUnit.SECONDS))
                assertTrue(manager.awaitSandboxDestroyerCallbacks(Duration.ZERO))
            } finally {
                releaseCallback.countDown()
                caller.shutdownNow()
            }
        }
    }

    @Test
    fun `destroy drains idle state and writes destroyed tombstone`() {
        val store = InMemoryPoolStateStore()
        val manager =
            SandboxPoolManager.builder()
                .stateStore(store)
                .connectionConfig(ConnectionConfig.builder().build())
                .ownerId("manager-1")
                .build()

        val result =
            manager.destroy(
                "old-pool",
                PoolDestroyOptions(
                    tombstoneTtl = Duration.ofMinutes(5),
                ),
            )

        assertEquals(PoolDestroyState.DESTROYED, result.state)
        assertEquals(0, result.drainedIdleCount)
        assertEquals(0, result.killedIdleCount)
        assertEquals(true, result.persistentStateCleared)
        assertEquals(PoolDestroyState.DESTROYED, store.getDestroyState("old-pool"))
        assertEquals(0, store.snapshotCounters("old-pool").idleCount)
        assertTrue(manager.awaitSandboxDestroyerCallbacks(Duration.ZERO))
        assertThrows(PoolDestroyedException::class.java) {
            store.putIdle("old-pool", "id-3")
        }
    }

    @Test
    fun `destroy keeps namespace destroying when clear state fails`() {
        val delegate = InMemoryPoolStateStore()
        val store = ClearFailsStore(delegate)
        val manager =
            SandboxPoolManager.builder()
                .stateStore(store)
                .connectionConfig(ConnectionConfig.builder().build())
                .ownerId("manager-1")
                .build()

        assertThrows(PoolDestroyIncompleteException::class.java) {
            manager.destroy(
                "old-pool",
                PoolDestroyOptions(
                    tombstoneTtl = Duration.ofMinutes(5),
                ),
            )
        }

        assertEquals(PoolDestroyState.DESTROYING, delegate.getDestroyState("old-pool"))
    }

    private class ClearFailsStore(
        private val delegate: InMemoryPoolStateStore,
    ) : PoolStateStore by delegate {
        override fun clearPoolState(poolName: String) {
            throw IllegalStateException("clear failed")
        }
    }

    @Test
    fun `shutdown racing reconcile PoolDestroyedException does not self-deadlock`() {
        val delegate = InMemoryPoolStateStore()
        val tickEntered = CountDownLatch(1)
        val allowThrow = CountDownLatch(1)
        val store =
            object : PoolStateStore by delegate {
                override fun tryAcquirePrimaryLock(
                    poolName: String,
                    ownerId: String,
                    ttl: Duration,
                ): Boolean {
                    tickEntered.countDown()
                    allowThrow.await(2, TimeUnit.SECONDS)
                    throw PoolDestroyedException("Pool namespace is DESTROYED: pool_name=$poolName")
                }
            }

        val pool =
            SandboxPool.builder()
                .poolName("race-pool")
                .ownerId("owner-1")
                .maxIdle(0)
                .stateStore(store)
                .connectionConfig(ConnectionConfig.builder().disableMetrics().build())
                .creationSpec(PoolCreationSpec.builder().image("ubuntu").build())
                .acquireSkipHealthCheck()
                .warmupSkipHealthCheck()
                .build()

        pool.start()
        assertTrue(tickEntered.await(2, TimeUnit.SECONDS))

        val startNanos = System.nanoTime()
        val releaseThread =
            Thread {
                Thread.sleep(20)
                allowThrow.countDown()
            }
        releaseThread.start()
        pool.shutdown(false)
        releaseThread.join(1000)

        val elapsedMillis = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - startNanos)
        assertTrue(elapsedMillis < 2000, "shutdown took ${elapsedMillis}ms (expected < 2000ms without 10s self-deadlock)")
    }
}
