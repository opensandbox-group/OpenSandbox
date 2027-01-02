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

package com.alibaba.opensandbox.sandbox.domain.pool

import com.alibaba.opensandbox.sandbox.Sandbox

enum class PooledSandboxDestroyReason {
    RECONCILE_EXPIRED,
    RECONCILE_EXCESS,
    ACQUIRE_STALE,
    ACQUIRE_UNHEALTHY,
    ACQUIRE_ROLLBACK,
    WARMUP_ROLLBACK,
    RELEASE_ALL_IDLE,
    POOL_DESTROY,
}

enum class PooledSandboxKillOutcome {
    KILLED,
    NOT_FOUND,
    FAILED,
}

data class PooledSandboxDestroyContext(
    val poolName: String,
    val ownerId: String,
    val sandboxId: String,
    val reason: PooledSandboxDestroyReason,
    val killOutcome: PooledSandboxKillOutcome,
    val sandbox: Sandbox? = null,
)

/** Called asynchronously after an unclaimed sandbox's deletion attempt. On FAILED the sandbox may still be running. */
fun interface PooledSandboxDestroyer {
    fun destroy(context: PooledSandboxDestroyContext)
}
