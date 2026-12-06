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

package com.alibaba.opensandbox.sandbox.domain.services

import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics

/**
 * Closeable stream of real-time [SandboxMetrics] snapshots from `/metrics/watch`.
 *
 * Always consume inside `use { ... }` (Kotlin) or `try-with-resources` (Java) so the
 * underlying HTTP connection is closed immediately when iteration stops early. Calling
 * [close] from another thread cancels an in-flight read cleanly.
 */
interface MetricsStream : Iterable<SandboxMetrics>, AutoCloseable {
    override fun close()
}

/**
 * Callback invoked for each streamed [SandboxMetrics] snapshot.
 */
fun interface MetricsHandler {
    /**
     * Handles a single metrics snapshot.
     *
     * @param metrics Latest resource utilization snapshot
     * @return `true` to keep streaming, or `false` to stop and close the stream
     */
    fun onMetrics(metrics: SandboxMetrics): Boolean
}

/**
 * Metrics collection and monitoring operations for sandbox environments.
 */
interface Metrics {
    /**
     * Retrieves current resource utilization metrics for a sandbox.
     *
     * @param sandboxId Unique identifier of the target sandbox
     * @return Current resource utilization snapshot
     */
    fun getMetrics(sandboxId: String): SandboxMetrics

    /**
     * Opens a real-time stream of resource utilization metrics (`GET /metrics/watch`).
     *
     * @param sandboxId Unique identifier of the target sandbox
     * @return A closeable [MetricsStream] yielding snapshots (~1s cadence)
     */
    fun watchMetrics(sandboxId: String): MetricsStream {
        throw UnsupportedOperationException("The metrics adapter does not support streaming metrics")
    }

    /**
     * Streams real-time resource utilization metrics until [handler] returns `false`
     * or the stream ends, closing the underlying connection automatically.
     *
     * @param sandboxId Unique identifier of the target sandbox
     * @param handler Callback receiving each [SandboxMetrics] snapshot
     */
    fun watchMetrics(
        sandboxId: String,
        handler: MetricsHandler,
    ) {
        watchMetrics(sandboxId).use { stream ->
            for (metrics in stream) {
                if (!handler.onMetrics(metrics)) {
                    break
                }
            }
        }
    }
}
