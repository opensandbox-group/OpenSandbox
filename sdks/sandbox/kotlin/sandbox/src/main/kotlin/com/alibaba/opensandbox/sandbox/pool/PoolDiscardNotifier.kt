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
import java.util.concurrent.CompletableFuture

internal class PoolDiscardNotifier(
    private val poolName: String,
    private val ownerId: String,
    private val destroyer: PooledSandboxDestroyer?,
) {
    fun afterKill(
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
        dispatch(sandboxId, reason, outcome, sandbox)
    }

    fun skipped(
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
    ) {
        dispatch(sandboxId, reason, PooledSandboxKillOutcome.FAILED, null)
    }

    private fun dispatch(
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
        outcome: PooledSandboxKillOutcome,
        sandbox: Sandbox?,
    ) {
        val callback = destroyer ?: return
        val context = PooledSandboxDestroyContext(poolName, ownerId, sandboxId, reason, outcome, sandbox)
        CompletableFuture.runAsync {
            try {
                callback.destroy(context)
            } catch (failure: Throwable) {
                logger.warn("Pool discard callback failed: pool_name={} sandbox_id={}", poolName, sandboxId, failure)
            }
        }
    }

    fun kill(
        sandbox: Sandbox,
        reason: PooledSandboxDestroyReason,
    ) {
        if (destroyer == null) sandbox.kill() else kill(sandbox.id, reason, sandbox) { sandbox.kill() }
    }

    inline fun kill(
        sandboxId: String,
        reason: PooledSandboxDestroyReason,
        sandbox: Sandbox? = null,
        action: () -> Unit,
    ) {
        try {
            action()
        } catch (failure: Throwable) {
            afterKill(sandboxId, reason, failure, sandbox)
            throw failure
        }
        afterKill(sandboxId, reason, null, sandbox)
    }

    companion object {
        private val logger = LoggerFactory.getLogger(PoolDiscardNotifier::class.java)
    }
}
