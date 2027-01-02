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

import com.alibaba.opensandbox.sandbox.Sandbox
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyContext
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyReason
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyer
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxKillOutcome
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.isSandboxNotFound
import org.slf4j.LoggerFactory
import java.time.Duration
import java.util.concurrent.CompletableFuture
import java.util.concurrent.RejectedExecutionException
import java.util.concurrent.locks.ReentrantLock
import kotlin.concurrent.withLock

internal class PoolDiscardNotifier(
    private val ownerId: String,
    private val destroyer: PooledSandboxDestroyer?,
) {
    private val lock = ReentrantLock()
    private val drained = lock.newCondition()
    private var pending = 0

    fun awaitCallbacks(timeout: Duration): Boolean {
        require(!timeout.isNegative) { "timeout must be non-negative" }
        var remaining = timeout.coerceAtMost(Duration.ofNanos(Long.MAX_VALUE)).toNanos()
        return lock.withLock {
            while (pending > 0 && remaining > 0) {
                remaining = drained.awaitNanos(remaining)
            }
            pending == 0
        }
    }

    fun afterKill(
        poolName: String,
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
        failure: Throwable?,
        sandbox: Sandbox? = null,
    ) {
        val outcome =
            when {
                failure == null -> PooledSandboxKillOutcome.KILLED
                failure.isSandboxNotFound() -> PooledSandboxKillOutcome.NOT_FOUND
                else -> PooledSandboxKillOutcome.FAILED
            }
        dispatch(poolName, sandboxId, reason, outcome, sandbox)
    }

    fun skipped(
        poolName: String,
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
    ) {
        dispatch(poolName, sandboxId, reason, PooledSandboxKillOutcome.FAILED, null)
    }

    private fun dispatch(
        poolName: String,
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
        outcome: PooledSandboxKillOutcome,
        sandbox: Sandbox?,
    ) {
        val callback = destroyer ?: return
        val context = PooledSandboxDestroyContext(poolName, ownerId, sandboxId, reason, outcome, sandbox)
        lock.withLock { pending++ }
        try {
            CompletableFuture.runAsync {
                try {
                    callback.destroy(context)
                } catch (failure: Throwable) {
                    logger.warn("Pool discard callback failed: pool_name={} sandbox_id={}", poolName, sandboxId, failure)
                } finally {
                    completeCallback()
                }
            }
        } catch (failure: RejectedExecutionException) {
            completeCallback()
            logger.warn("Pool discard callback was rejected: pool_name={} sandbox_id={}", poolName, sandboxId, failure)
        }
    }

    private fun completeCallback() {
        lock.withLock {
            pending--
            if (pending == 0) drained.signalAll()
        }
    }

    fun kill(
        poolName: String,
        sandbox: Sandbox,
        reason: PooledSandboxDestroyReason,
    ) {
        if (destroyer == null) sandbox.kill() else kill(poolName, sandbox.id, reason, sandbox) { sandbox.kill() }
    }

    inline fun kill(
        poolName: String,
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
        sandbox: Sandbox? = null,
        action: () -> Unit,
    ) {
        try {
            action()
        } catch (failure: Throwable) {
            afterKill(poolName, sandboxId, reason, failure, sandbox)
            throw failure
        }
        afterKill(poolName, sandboxId, reason, null, sandbox)
    }

    companion object {
        private val logger = LoggerFactory.getLogger(PoolDiscardNotifier::class.java)
    }
}
