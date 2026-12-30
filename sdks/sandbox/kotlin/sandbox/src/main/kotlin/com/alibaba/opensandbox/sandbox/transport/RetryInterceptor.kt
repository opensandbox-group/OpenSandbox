/*
 * Copyright 2026 The OpenSandbox Authors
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

package com.alibaba.opensandbox.sandbox.transport

import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxWakeTimeoutException
import okhttp3.Interceptor
import okhttp3.Response
import org.slf4j.LoggerFactory
import java.io.IOException
import java.io.InterruptedIOException
import java.net.ConnectException
import java.net.NoRouteToHostException
import java.net.SocketTimeoutException
import java.net.UnknownHostException
import java.time.Duration
import java.util.Random
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLException
import javax.net.ssl.SSLHandshakeException

/**
 * OkHttp application interceptor enforcing a [RetryPolicy].
 *
 * Non-streaming clients install the full policy; SSE clients install
 * [RetryPolicy.forStreaming] so generic retries and total deadlines stay
 * disabled while OSEP-0024 wake-timeout responses (`503` with
 * `OpenSandbox-Wake: expired`) are retried during stream establishment.
 *
 * OkHttp `RequestBody` is re-readable by default (`isOneShot() == false`), so
 * replay is safe. Streaming bodies with unknown content length
 * (`contentLength() == -1`, e.g.  InputStream wrappers from the filesystem
 * adapters) are treated as non-replayable to avoid truncation.
 */
class RetryInterceptor
    @JvmOverloads
    constructor(
        private val policy: RetryPolicy,
        private val rng: Random = Random(),
        private val sleeper: (Duration) -> Unit = ::defaultSleeper,
    ) : Interceptor {
        private val logger = LoggerFactory.getLogger(RetryInterceptor::class.java)

        override fun intercept(chain: Interceptor.Chain): Response = intercept(chain, System::nanoTime)

        internal fun intercept(
            chain: Interceptor.Chain,
            nanoTime: () -> Long,
        ): Response {
            val request = chain.request()
            val method = request.method.uppercase()
            // OkHttp RequestBody is re-readable by default (isOneShot() ==
            // false), but the SDK wraps InputStream uploads in anonymous
            // RequestBody subclasses that do not override isOneShot() even
            // though their stream can only be consumed once.
            // contentLength() == -1 signals an unknown-length streaming body
            // — treat it as non-replayable for status-code retries.
            val bodyReplayable =
                request.body?.isOneShot() != true &&
                    request.body?.contentLength() != -1L

            val start = nanoTime()
            var previousSleep: Duration = Duration.ZERO
            var retriesUsed = 0
            var wakeAttemptsUsed = 0
            var lastWake: RetryEvent? = null
            val wakeDeadline = policy.wakeOverallDeadline
            // Shared across the generic and wake paths so RetryEvent.attempt
            // stays monotonic when a request sees both (e.g. a bare 503 retried
            // once, then a marked wake 503).
            var attemptsMade = 0
            var lastException: IOException? = null

            while (true) {
                // Surface caller cancellation immediately — do not retry.
                if (chain.call().isCanceled()) {
                    lastException?.let { throw it }
                    throw IOException("call cancelled")
                }
                val elapsedBefore = Duration.ofNanos(nanoTime() - start)
                // The caller's overall deadline takes precedence if both budgets
                // expire during the same wait.
                policy.overallDeadline?.let { deadline ->
                    val remaining = deadline.minus(elapsedBefore)
                    if (remaining <= Duration.ZERO) {
                        throw RetryDeadlineExceededException(
                            "retry overallDeadline exceeded before next attempt",
                            lastException,
                        )
                    }
                }

                // A scheduler can resume late even when the requested wait fit.
                if (wakeAttemptsUsed > 0 && wakeDeadline != null && elapsedBefore >= wakeDeadline) {
                    lastWake?.let {
                        throw SandboxWakeTimeoutException(
                            message = "sandbox wake timeout during wake backoff",
                            attempts = wakeAttemptsUsed,
                            waited = elapsedBefore,
                            requestId = it.requestId,
                        )
                    }
                    throw lastException ?: RetryDeadlineExceededException("wake deadline exceeded before next attempt")
                }

                // Clamp per-attempt timeouts: apply perAttemptTimeout and remaining
                // overallDeadline, whichever is tighter. OkHttp chain.with*Timeout
                // returns a new Chain with the timeout lowered (not raised), so
                // default values from the caller's OkHttpClient are preserved when
                // these knobs are unset.
                var effectiveChain = chain
                val perAttemptMs = computePerAttemptTimeoutMs(elapsedBefore)
                if (perAttemptMs != null) {
                    // A remaining deadline above Int.MAX_VALUE millis overflows toInt()
                    // into a negative value; cap it at OkHttp's limit instead of
                    // collapsing the per-attempt timeouts to ~1ms.
                    val ms = minOf(perAttemptMs, Int.MAX_VALUE.toLong()).toInt()
                    effectiveChain = effectiveChain.withConnectTimeout(ms, TimeUnit.MILLISECONDS)
                    effectiveChain = effectiveChain.withReadTimeout(ms, TimeUnit.MILLISECONDS)
                    effectiveChain = effectiveChain.withWriteTimeout(ms, TimeUnit.MILLISECONDS)
                }

                var response: Response? = null
                var exception: IOException? = null
                val outcome: Outcome =
                    try {
                        response = effectiveChain.proceed(request)
                        outcomeForResponse(response.code)
                    } catch (e: InterruptedIOException) {
                        // A caller interrupt is cancellation, not a retryable
                        // timeout. Preserve the flag and surface the original
                        // exception before the retry decision can schedule work.
                        if (Thread.currentThread().isInterrupted) {
                            throw e
                        }
                        exception = e
                        classifyIoException(e)
                    } catch (e: IOException) {
                        exception = e
                        classifyIoException(e)
                    }

                attemptsMade += 1

                val elapsedAfter = Duration.ofNanos(nanoTime() - start)
                val cancelled = chain.call().isCanceled()

                // OSEP-0024 wake-timeout branch: a 503 carrying the gateway-owned
                // `OpenSandbox-Wake: expired` marker proves the request was parked
                // and never forwarded, so the original request is resent for any
                // method after waiting per `Retry-After` — budget permitting. A
                // non-replayable body falls back to the bare-503 rules below. After
                // a redirect the marker only covers the last hop: the original
                // request may already have run, so it is not resent.
                if (
                    policy.wakeRetryEnabled &&
                    !cancelled &&
                    exception == null &&
                    response != null &&
                    isWakeTimeoutResponse(response.code, response.header(WAKE_MARKER_HEADER)) &&
                    response.priorResponse == null &&
                    bodyReplayable
                ) {
                    wakeAttemptsUsed += 1
                    val retryAfter = resolveWakeRetryAfter(response.header("Retry-After"))
                    val elapsedNow = Duration.ofNanos(nanoTime() - start)
                    if (!shouldRetryWake(wakeAttemptsUsed, policy, elapsedNow, retryAfter)) {
                        val requestId = response.header("X-Request-ID")
                        val rawBody =
                            response.use {
                                try {
                                    it.body?.string()
                                } catch (_: IOException) {
                                    null
                                }
                            }
                        throw SandboxWakeTimeoutException(
                            message =
                                "sandbox wake timeout: restore did not finish within the wake retry budget; " +
                                    "the request was never forwarded and is safe to retry",
                            attempts = wakeAttemptsUsed,
                            waited = elapsedNow,
                            requestId = requestId,
                            responseBody = rawBody,
                        )
                    }
                    // A marked wake may spend the last of its budget waiting.
                    // The pre-dispatch check then reports the timeout without
                    // another request. The caller's deadline also caps this wait.
                    var sleepFor = retryAfter
                    policy.overallDeadline?.let { deadline ->
                        val remaining = deadline.minus(elapsedNow)
                        if (sleepFor > remaining) {
                            sleepFor = if (remaining.isNegative) Duration.ZERO else remaining
                        }
                    }

                    // Mirror the regular retry path: log and fire onRetry before
                    // each wake sleep so callers with hooks observe the wait.
                    val wakeRequestId = response.header("X-Request-ID")
                    val wakeEvent =
                        RetryEvent(
                            attempt = attemptsMade + 1,
                            retriesUsed = wakeAttemptsUsed,
                            method = method,
                            url = request.url.toString(),
                            cause = RetryCause.WAKE_TIMEOUT,
                            statusCode = response.code,
                            backoff = sleepFor,
                            requestId = wakeRequestId,
                            exception = null,
                        )
                    logger.warn(
                        "wake retrying {} {}: attempt={} cause={} status=503 backoff={}ms request_id={}",
                        wakeEvent.method,
                        wakeEvent.url,
                        wakeEvent.attempt,
                        wakeEvent.cause.value,
                        wakeEvent.backoff.toMillis(),
                        wakeEvent.requestId,
                    )
                    policy.onRetry?.let { hook ->
                        try {
                            hook(wakeEvent)
                        } catch (e: Exception) {
                            logger.warn("RetryPolicy.onRetry callback raised", e)
                        }
                    }

                    lastWake = wakeEvent
                    lastException = null
                    response.close()
                    sleeper(sleepFor)
                    if (Thread.currentThread().isInterrupted) {
                        throw IOException("call interrupted during wake backoff")
                    }
                    continue
                }

                val retry =
                    shouldRetry(
                        method = method,
                        outcome = outcome,
                        retriesUsed = retriesUsed,
                        policy = policy,
                        elapsed = elapsedAfter,
                        cancelled = cancelled,
                        bodyReplayable = bodyReplayable,
                    )

                if (!retry) {
                    if (exception != null) throw exception
                    return response!!
                }

                lastWake = null
                lastException = exception

                // Compute backoff: honor Retry-After when present.
                var retryAfter: Duration? = null
                if (response != null) {
                    retryAfter = applyRetryAfterCap(parseRetryAfter(response.header("Retry-After")))
                }
                var sleepFor =
                    retryAfter
                        ?: computeBackoff(retriesUsed, policy, previousSleep, rng)

                // Clamp the sleep to the remaining overall deadline so a long
                // Retry-After or backoff cannot push us past the caller budget.
                policy.overallDeadline?.let { deadline ->
                    val remaining = deadline.minus(elapsedAfter)
                    if (sleepFor > remaining) {
                        sleepFor = if (remaining.isNegative) Duration.ZERO else remaining
                    }
                }

                // An ordinary retry must leave time to dispatch. If the wait
                // would use it all, preserve the readable response or I/O error.
                if (wakeAttemptsUsed > 0 && wakeDeadline != null && sleepFor >= wakeDeadline.minus(elapsedAfter)) {
                    if (exception != null) throw exception
                    return response!!
                }

                // Do not sleep when the call has been cancelled: this avoids a
                // pointless wait when the caller already requested termination.
                if (chain.call().isCanceled()) {
                    response?.close()
                    lastException?.let { throw it }
                    throw IOException("call cancelled")
                }

                val requestId = response?.header("X-Request-ID")
                val statusCode = response?.code
                val event =
                    RetryEvent(
                        attempt = attemptsMade + 1,
                        retriesUsed = retriesUsed,
                        method = method,
                        url = request.url.toString(),
                        cause = outcome.cause,
                        statusCode = statusCode,
                        backoff = sleepFor,
                        requestId = requestId,
                        exception = exception,
                    )
                logger.warn(
                    "retrying {} {}: attempt={} cause={} status={} backoff={}ms request_id={}",
                    event.method,
                    event.url,
                    event.attempt,
                    event.cause.value,
                    event.statusCode,
                    event.backoff.toMillis(),
                    event.requestId,
                )
                policy.onRetry?.let { hook ->
                    try {
                        hook(event)
                    } catch (e: Exception) {
                        logger.warn("RetryPolicy.onRetry callback raised", e)
                    }
                }

                // Release the retried response body so the connection returns to
                // the pool before the next attempt.
                response?.close()

                retriesUsed += 1
                previousSleep = sleepFor
                sleeper(sleepFor)
                // If a thread interruption woke the sleeper, propagate it without
                // clearing the flag so callers can continue to observe cancellation.
                // The next loop iteration's isCanceled() check handles OkHttp
                // cancellations; this covers JVM-level thread interruption.
                if (Thread.currentThread().isInterrupted) {
                    lastException?.let { throw it }
                    throw IOException("call interrupted during backoff")
                }
            }
        }

        private fun outcomeForResponse(code: Int): Outcome =
            Outcome(
                isTransportError = false,
                statusCode = code,
                cause = RetryCause.forStatus(code),
            )

        /**
         * Bound the current attempt by [RetryPolicy.perAttemptTimeout] and the
         * remaining [RetryPolicy.overallDeadline], whichever is tighter.
         *
         * Returns the tightest per-phase timeout in milliseconds for this attempt,
         * or `null` when neither knob is set and default OkHttp timeouts should be
         * used.
         */
        private fun computePerAttemptTimeoutMs(elapsed: Duration): Long? {
            val limit: Duration? =
                when {
                    policy.perAttemptTimeout != null && policy.overallDeadline != null -> {
                        val remaining = policy.overallDeadline!! - elapsed
                        if (remaining <= Duration.ZERO) {
                            Duration.ZERO
                        } else {
                            minOf(
                                policy.perAttemptTimeout!!,
                                remaining,
                            )
                        }
                    }
                    policy.perAttemptTimeout != null -> policy.perAttemptTimeout
                    policy.overallDeadline != null -> maxOf(policy.overallDeadline!! - elapsed, Duration.ZERO)
                    else -> null
                }
            return limit?.let {
                val ms = it.toMillis()
                if (ms <= 0) null else ms
            }
        }

        /**
         * Classify an OkHttp-thrown [IOException].
         *
         * - Connect failures (DNS, TCP connect, TLS): pre-send, safe on any method.
         * - Read timeouts: post-send, idempotent only.
         * - Other IO errors: opaque, idempotent only.
         */
        private fun classifyIoException(e: IOException): Outcome {
            // Connect timeout: OkHttp raises SocketTimeoutException whose message
            // contains "connect". Distinguish from read timeout heuristically.
            if (e is SocketTimeoutException) {
                val msg = e.message?.lowercase().orEmpty()
                return if (msg.contains("connect")) {
                    Outcome(isTransportError = true, isPreSend = true, cause = RetryCause.PRE_SEND)
                } else {
                    Outcome(isTransportError = true, cause = RetryCause.READ_TIMEOUT)
                }
            }
            if (e is ConnectException ||
                e is UnknownHostException ||
                e is NoRouteToHostException
            ) {
                return Outcome(isTransportError = true, isPreSend = true, cause = RetryCause.PRE_SEND)
            }
            // SSLHandshakeException is pre-send (handshake never completed).
            if (e is SSLHandshakeException) {
                return Outcome(isTransportError = true, isPreSend = true, cause = RetryCause.PRE_SEND)
            }
            // Generic SSL failures do not reveal whether request bytes were sent.
            // Treat them as opaque transport failures so only idempotent methods
            // are eligible for retry.
            if (e is SSLException) {
                return Outcome(
                    isTransportError = true,
                    isOpaqueTransport = true,
                    cause = RetryCause.OPAQUE_TRANSPORT,
                )
            }
            // Generic InterruptedIOException that is not a socket timeout: treat as
            // a post-send read timeout for observability.
            if (e is InterruptedIOException) {
                return Outcome(isTransportError = true, cause = RetryCause.READ_TIMEOUT)
            }
            // Any other IOException (e.g. connection reset mid-stream, unexpected
            // EOF): opaque, retry on idempotent methods only.
            return Outcome(
                isTransportError = true,
                isOpaqueTransport = true,
                cause = RetryCause.OPAQUE_TRANSPORT,
            )
        }
    }

// Injectable-for-tests default sleeper; real code blocks the calling thread.
// Uses Thread.sleep() (interruptible) so cancellation during backoff is surfaced
// via InterruptedException → isCanceled() check on the next loop iteration.
private fun defaultSleeper(duration: Duration) {
    val millis = duration.toMillis()
    if (millis > 0) {
        try {
            Thread.sleep(millis)
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
        }
    }
}

/**
 * Raised by [RetryInterceptor] when the overall retry deadline is exceeded before
 * the next attempt. Mapped to `SandboxTimeoutException` by the exception converter.
 */
class RetryDeadlineExceededException(
    message: String,
    cause: Throwable? = null,
) : IOException(message, cause)
