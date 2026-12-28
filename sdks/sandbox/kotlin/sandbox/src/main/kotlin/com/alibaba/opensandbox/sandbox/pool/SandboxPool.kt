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
import com.alibaba.opensandbox.sandbox.SandboxManager
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolAcquireFailedException
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolDestroyedException
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolEmptyException
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolNotRunningException
import com.alibaba.opensandbox.sandbox.domain.exceptions.PoolStateStoreUnavailableException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxReadyTimeoutException
import com.alibaba.opensandbox.sandbox.domain.pool.AcquirePolicy
import com.alibaba.opensandbox.sandbox.domain.pool.IdleEntry
import com.alibaba.opensandbox.sandbox.domain.pool.PoolConfig
import com.alibaba.opensandbox.sandbox.domain.pool.PoolCreationSpec
import com.alibaba.opensandbox.sandbox.domain.pool.PoolDestroyState
import com.alibaba.opensandbox.sandbox.domain.pool.PoolLifecycleState
import com.alibaba.opensandbox.sandbox.domain.pool.PoolSnapshot
import com.alibaba.opensandbox.sandbox.domain.pool.PoolState
import com.alibaba.opensandbox.sandbox.domain.pool.PoolStateStore
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxCreateContext
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxCreator
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyReason
import com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxDestroyer
import com.alibaba.opensandbox.sandbox.domain.pool.SandboxPreparer
import com.alibaba.opensandbox.sandbox.infrastructure.pool.PoolReconciler
import com.alibaba.opensandbox.sandbox.infrastructure.pool.ReconcileState
import com.alibaba.opensandbox.sandbox.internal.PoolTracer
import com.alibaba.opensandbox.sandbox.internal.WarmupTrace
import com.alibaba.opensandbox.sandbox.internal.isCausedByInterruption
import com.alibaba.opensandbox.sandbox.isAuthRejection
import okhttp3.ConnectionPool
import org.slf4j.LoggerFactory
import java.time.Duration
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.DelayQueue
import java.util.concurrent.Delayed
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.RejectedExecutionException
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.ScheduledFuture
import java.util.concurrent.Semaphore
import java.util.concurrent.SynchronousQueue
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicIntegerArray
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicLongArray
import java.util.concurrent.atomic.AtomicReference
import java.util.concurrent.atomic.LongAdder
import java.util.concurrent.locks.Condition
import java.util.concurrent.locks.ReentrantLock
import java.util.concurrent.locks.ReentrantReadWriteLock
import kotlin.concurrent.withLock
import kotlin.math.ceil

/**
 * Client-side sandbox pool for acquiring ready sandboxes with predictable latency.
 *
 * The pool maintains an idle buffer of clean, borrowable sandboxes. Callers [acquire] a sandbox,
 * use it, and terminate it via [Sandbox.kill] when done. No return/finalize API; sandboxes are ephemeral.
 *
 * Uses [PoolStateStore] for idle membership and primary lock; runs a background reconcile loop
 * when started. Replenish is leader-gated; acquire is allowed on all nodes.
 *
 * ## Usage
 *
 * ```kotlin
 * val pool = SandboxPool.builder()
 *     .poolName("my-pool")
 *     .ownerId("worker-1")
 *     .maxIdle(5)
 *     .stateStore(InMemoryPoolStateStore())
 *     .connectionConfig(connectionConfig)
 *     .creationSpec(PoolCreationSpec.builder().image("ubuntu:22.04").build())
 *     .build()
 * pool.start()
 *
 * val sandbox = pool.acquire(sandboxTimeout = Duration.ofMinutes(30), policy = AcquirePolicy.DIRECT_CREATE)
 * try {
 *     // use sandbox
 * } finally {
 *     sandbox.kill()
 * }
 *
 * pool.shutdown(graceful = true)
 * ```
 *
 * @see PoolConfig
 */
class SandboxPool internal constructor(
    config: PoolConfig,
    private val sandboxManagerFactory: (ConnectionConfig) -> SandboxManager,
    idleSandboxConnector: ((String) -> Sandbox)?,
) {
    internal constructor(
        config: PoolConfig,
        sandboxManagerFactory: (ConnectionConfig) -> SandboxManager = { cfg ->
            SandboxManager.builder().connectionConfig(cfg).build()
        },
    ) : this(
        config = config,
        sandboxManagerFactory = sandboxManagerFactory,
        idleSandboxConnector = null,
    )

    private val logger = LoggerFactory.getLogger(SandboxPool::class.java)

    private val config: PoolConfig = config
    private val stateStore: PoolStateStore = config.stateStore
    private val connectionConfig: ConnectionConfig = config.connectionConfig
    private val creationSpec: PoolCreationSpec = config.creationSpec
    private val sandboxCreator: PooledSandboxCreator? = config.sandboxCreator
    private val notifier = PoolDiscardNotifier(config.ownerId, config.sandboxDestroyer)
    private val reconcileState = ReconcileState(config.degradedThreshold)
    private val poolTracer = PoolTracer.from(config.connectionConfig)

    /**
     * A pool-wide shared OkHttp connection pool, created by the pool when the
     * user's [ConnectionConfig] does not carry one. Sized from
     * [PoolConfig.warmupConcurrency] so concurrent post-create warmups reuse
     * connections instead of each opening fresh TCP connections — at high
     * concurrency the per-sandbox connection churn otherwise causes
     * connection resets and retry amplification. Pool-managed: evicted when
     * the pool closes. Null when the user supplied their own pool.
     */
    private val sharedConnectionPool: ConnectionPool? =
        if (config.connectionConfig.connectionPool == null) {
            ConnectionPool(
                maxIdleConnections = maxOf(config.warmupConcurrency, 1),
                keepAliveDuration = DEFAULT_SHARED_POOL_KEEPALIVE_MINUTES,
                timeUnit = TimeUnit.MINUTES,
            )
        } else {
            null
        }

    /**
     * The [ConnectionConfig] used for direct create and idle connect. When
     * [sharedConnectionPool] was created it is injected here so foreground
     * sandbox clients reuse it. The pool's internal manager client and default
     * staged-warmup sandboxes are deliberately not part of this sharing.
     */
    private val poolConnectionConfig: ConnectionConfig =
        sharedConnectionPool?.let { connectionConfig.copyWithConnectionPool(it) } ?: connectionConfig

    /**
     * Temporary Sandbox instances used by staged warmup own their default connection pool so
     * thousands of mutually incompatible endpoint routes are not accumulated in one giant pool.
     * An explicitly user-provided connection pool is still honored. Health probes are
     * single-attempt because the DelayQueue owns health retry, interval, and TTL.
     */
    private val warmupConnectionConfig: ConnectionConfig =
        if (sharedConnectionPool == null) {
            poolConnectionConfig.copyForStagedWarmup()
        } else {
            connectionConfig.copyForStagedWarmup()
        }

    /**
     * The default idle-sandbox connector, resolved after [poolConnectionConfig]
     * so acquired sandboxes share the pool's connection pool.
     */
    private val idleSandboxConnector: (String) -> Sandbox =
        idleSandboxConnector ?: defaultIdleSandboxConnector(config, poolConnectionConfig)

    /** Exposed for tests: the pool-created shared connection pool, or null when user-provided. */
    internal fun sharedConnectionPoolForTests(): ConnectionPool? = sharedConnectionPool

    /** Exposed for tests: the resolved upper bound of the elastic create executor. */
    internal fun createExecutorMaxSizeForTests(): Int = createExecutorMaxSize()

    internal fun delayQueueSizeForTests(): Int = currentRun?.delayQueue?.size ?: 0

    /** Forces the current leader's periodic summary deadline for deterministic log assertions. */
    internal fun logPoolSummaryForTests() {
        currentRun?.let { run ->
            run.nextSummaryNanos.set(0L)
            maybeLogPoolSummary(run)
        }
    }

    @Volatile
    private var currentMaxIdle: Int = config.maxIdle

    private val lifecycleState = AtomicReference(LifecycleState.NOT_STARTED)
    private var sandboxManager: SandboxManager? = null
    private var scheduler: ScheduledExecutorService? = null
    private var createExecutor: ExecutorService? = null
    private var warmupExecutor: ExecutorService? = null
    private var warmupDispatcher: ExecutorService? = null
    private var reconcileTask: ScheduledFuture<*>? = null
    private var primaryHeartbeatTask: ScheduledFuture<*>? = null
    private val runSequence = AtomicLong(0)

    @Volatile
    private var currentRun: RunContext? = null

    /**
     * Starts the pool: begins the background reconcile loop and, if [PoolConfig.maxIdle] > 0,
     * triggers an immediate warmup tick.
     */
    @Synchronized
    fun start() {
        if (lifecycleState.get() == LifecycleState.RUNNING || lifecycleState.get() == LifecycleState.STARTING) {
            return
        }
        lifecycleState.set(LifecycleState.STARTING)
        try {
            ensurePoolNamespaceActive()
            sandboxManager = createSandboxManager()
            stateStore.setIdleEntryTtl(config.poolName, config.idleTimeout)
            stateStore.setMaxIdle(config.poolName, config.maxIdle)
            val createExec = createElasticExecutor(createExecutorMaxSize(), "create")
            val warmupExec = createElasticExecutor(config.warmupConcurrency, "warmup")
            val dispatcher =
                Executors.newSingleThreadExecutor { runnable ->
                    Thread(runnable, "sandbox-pool-warmup-dispatch-${config.poolName}").apply { isDaemon = true }
                }
            createExecutor = createExec
            warmupExecutor = warmupExec
            warmupDispatcher = dispatcher
            val exec =
                Executors.newSingleThreadScheduledExecutor { r ->
                    Thread(r, "sandbox-pool-reconcile-${config.poolName}").apply { isDaemon = true }
                }
            scheduler = exec
            val cancellationCleanupExec = createCancellationCleanupExecutor()
            val run =
                RunContext(
                    runSequence.incrementAndGet(),
                    exec,
                    createExec,
                    warmupExec,
                    cancellationCleanupExec,
                    config.warmupConcurrency,
                )
            currentRun = run
            dispatcher.execute { dispatchWarmups(run) }
            val primaryHeartbeatIntervalMs =
                minOf(
                    RECONCILE_INTERVAL_MS,
                    config.primaryLockTtl.dividedBy(3L).toMillis(),
                ).coerceAtLeast(1L)
            // The first reconcile may run immediately. Publish RUNNING only after all of its
            // dependencies are initialized, but before scheduling it so that tick is not skipped.
            lifecycleState.set(LifecycleState.RUNNING)
            primaryHeartbeatTask =
                exec.scheduleAtFixedRate(
                    {
                        try {
                            runPrimaryHeartbeat(run)
                        } catch (t: Throwable) {
                            // Keep periodic heartbeats alive after transient store failures.
                            logger.error("Pool primary heartbeat failed: pool_name={}", config.poolName, t)
                        }
                    },
                    primaryHeartbeatIntervalMs,
                    primaryHeartbeatIntervalMs,
                    TimeUnit.MILLISECONDS,
                )
            reconcileTask =
                exec.scheduleAtFixedRate(
                    {
                        try {
                            runReconcileTick(run)
                        } catch (t: Throwable) {
                            // Keep periodic scheduling alive even if one tick fails unexpectedly.
                            logger.error("Pool reconcile tick failed unexpectedly: pool_name={}", config.poolName, t)
                        }
                    },
                    if (config.maxIdle > 0) 0 else RECONCILE_INTERVAL_MS,
                    RECONCILE_INTERVAL_MS,
                    TimeUnit.MILLISECONDS,
                )
            logger.info(
                "Pool started: pool_name={} state={} maxIdle={}",
                config.poolName,
                LifecycleState.RUNNING,
                currentMaxIdle,
            )
        } catch (e: Exception) {
            stopReconcile()
            closeProvider()
            lifecycleState.set(LifecycleState.STOPPED)
            logger.error("Pool start failed: pool_name={}", config.poolName, e)
            throw e
        }
    }

    /**
     * Acquires a sandbox from the pool or creates one directly per policy.
     *
     * 1. Tries to take an idle sandbox ID from the store and connect.
     * 2. If connect fails (stale ID), removes the ID, best-effort kill, then applies the policy:
     *    - [AcquirePolicy.FAIL_FAST] / [AcquirePolicy.DIRECT_CREATE]: no retry across idles;
     *      FAIL_FAST throws, DIRECT_CREATE falls through to lifecycle create.
     *    - [AcquirePolicy.RETRY_NEXT_IDLE] / [AcquirePolicy.RETRY_NEXT_IDLE_THEN_CREATE]:
     *      skip the bad candidate and try the next idle up to [PoolConfig.maxAcquireRetries]
     *      total attempts. On exhaustion, `_THEN_CREATE` falls through to lifecycle create;
     *      the retry-only variant throws [PoolAcquireFailedException].
     *    A connect rejected with 401 or 403 is rethrown as it is under every policy, after the
     *    candidate is removed: no other idle and no direct create can fix rejected credentials.
     * 3. Under [AcquirePolicy.FAIL_FAST] / [AcquirePolicy.RETRY_NEXT_IDLE]:
     *    - throws [PoolEmptyException] when idle buffer is empty (no candidate ever seen);
     *    - throws [PoolAcquireFailedException] with `cause` set to the last connect failure
     *      when at least one idle candidate was attempted.
     * 4. If pool is not RUNNING (e.g. DRAINING/STOPPED), throws [PoolNotRunningException].
     *
     * @param sandboxTimeout Optional duration to set on the acquired sandbox (applied via renew after connect).
     * @param policy Behavior on idle-empty / candidate failure (default: [AcquirePolicy.DIRECT_CREATE]).
     * @return A connected [Sandbox] instance. Caller must call [Sandbox.kill] when done.
     * @throws PoolNotRunningException when pool lifecycle state is not RUNNING.
     * @throws PoolEmptyException when the effective policy throws and idle was empty.
     * @throws PoolAcquireFailedException when the effective policy throws and an idle candidate was attempted.
     * @throws SandboxException for lifecycle create/connect/renew errors.
     */
    @JvmOverloads
    fun acquire(
        sandboxTimeout: Duration? = null,
        policy: AcquirePolicy = AcquirePolicy.DIRECT_CREATE,
    ): Sandbox {
        if (lifecycleState.get() != LifecycleState.RUNNING) {
            val state = lifecycleState.get()
            throwIfPoolNamespaceDestroyed()
            logger.info("Pool not running, acquire rejected: pool_name={} state={}", config.poolName, state)
            throw PoolNotRunningException("Cannot acquire when pool state is $state")
        }
        val run = currentRun ?: throw PoolNotRunningException("Cannot acquire without an active pool run")
        val poolName = config.poolName
        val pendingKill = ArrayList<String>()
        beginOperation(run)
        try {
            ensureAcquireRunActive(run)
            ensurePoolNamespaceActiveForAcquire(policy)
            val maxAttempts = effectiveMaxIdleAttempts(policy)
            // Accumulate discarded-alive sandbox IDs across all take iterations so we schedule
            // a single deferred cleanup, instead of one kill batch per retry.
            var lastSandboxId: String? = null
            var lastIdleConnectFailure: Exception? = null
            var attemptedAny = false
            var attempt = 0
            var loopExhausted = true
            while (attempt < maxAttempts) {
                attempt++
                val takeResult =
                    try {
                        // Linearize the active-run fence with the destructive take against retireRun.
                        // Otherwise an old acquire could pop an idle committed by a restarted run.
                        // Acquires and warmup commits are mutually safe state-store operations, so
                        // they share the read side of the lifecycle fence instead of serializing.
                        run.runFence.readLock().withLock {
                            ensureAcquireRunActive(run)
                            stateStore.tryTakeIdle(poolName, config.acquireMinRemainingTtl)
                        }
                    } catch (e: PoolStateStoreUnavailableException) {
                        // State store outage. Per OSEP-0005, under policies that fall through to
                        // direct-create on empty idle we degrade to that fallback so the pool
                        // stays at least as available as raw SDK usage during store outages.
                        // Under non-fallthrough policies (FAIL_FAST / RETRY_NEXT_IDLE) we surface
                        // the outage as-is so callers can react.
                        if (!policyFallsThroughToDirectCreate(policy)) {
                            throw e
                        }
                        ensureAcquireRunActive(run)
                        logger.warn(
                            "Acquire: state store unavailable, falling through to direct create " +
                                "per policy={} error={}",
                            policy,
                            e.message,
                        )
                        loopExhausted = false
                        break
                    }
                if (takeResult.discardedAliveSandboxIds.isNotEmpty()) {
                    pendingKill.addAll(takeResult.discardedAliveSandboxIds)
                }
                val sandboxId = takeResult.sandboxId
                if (sandboxId == null) {
                    // Idle buffer drained mid-loop (or was empty from the start). Stop retrying —
                    // continuing would just pay another take round-trip for no gain.
                    loopExhausted = false
                    break
                }
                lastSandboxId = sandboxId
                attemptedAny = true
                val sandbox: Sandbox
                try {
                    sandbox = idleSandboxConnector(sandboxId)
                } catch (failure: Throwable) {
                    val restoreInterrupt = Thread.interrupted() || failure.isCausedByInterruption()
                    try {
                        discardAcquireCandidate(run, sandboxId, failure)
                        if (failure is PoolDestroyedException) throw failure
                        if (restoreInterrupt || failure !is Exception) throw failure
                        // Neither another idle nor a direct create can fix rejected credentials.
                        if (failure.isAuthRejection()) throw failure

                        lastIdleConnectFailure = failure
                        logger.warn(
                            "Idle connect failed (stale or unreachable), removed from pool: " +
                                "pool_name={} sandbox_id={} policy={} attempt={}/{} error={}",
                            poolName,
                            sandboxId,
                            policy,
                            attempt,
                            maxAttempts,
                            failure.message,
                        )
                        ensureAcquireRunActive(run)
                        ensurePoolNamespaceActive()
                        continue
                    } finally {
                        if (restoreInterrupt) {
                            Thread.currentThread().interrupt()
                        }
                    }
                }
                // Connect + readiness succeeded. From here on the sandbox is a healthy, borrowable
                // idle: renew and namespace failures are operation-wide and must not consume another
                // candidate. Dispose the popped sandbox before propagating either failure.
                try {
                    sandboxTimeout?.let { sandbox.renew(it) }
                } catch (failure: Throwable) {
                    disposeSandboxAfterAcquireFailure(sandbox, failure)
                    throw failure
                }
                ensurePoolNamespaceActiveOrDispose(sandbox)
                ensureAcquireRunActive(run, sandbox)
                logger.debug(
                    "Acquire from idle: pool_name={} sandbox_id={} policy={} attempt={}/{}",
                    poolName,
                    sandboxId,
                    policy,
                    attempt,
                    maxAttempts,
                )
                return sandbox
            }

            val reason =
                when {
                    !attemptedAny -> "idle buffer empty"
                    loopExhausted ->
                        "idle connect failed for $maxAttempts candidate(s); last sandbox_id=$lastSandboxId " +
                            "(stale or unreachable)"
                    else ->
                        "idle connect failed for sandbox_id=$lastSandboxId; idle buffer drained " +
                            "before reaching maxAcquireRetries=$maxAttempts"
                }
            if (!policyFallsThroughToDirectCreate(policy)) {
                logger.debug("Acquire no-fallback: pool_name={} policy={} reason={}", poolName, policy, reason)
                if (attemptedAny) {
                    throw PoolAcquireFailedException(
                        message = "Cannot acquire: $reason; policy is $policy",
                        cause = lastIdleConnectFailure,
                    )
                }
                throw PoolEmptyException("Cannot acquire: $reason; policy is $policy")
            }
            ensureAcquireRunActive(run)
            ensurePoolNamespaceActiveForAcquire(policy)
            logger.debug("Acquire direct create: pool_name={} reason={} policy={}", poolName, reason, policy)
            val sandbox = directCreate(sandboxTimeout, policy)
            ensureAcquireRunActive(run, sandbox)
            return sandbox
        } finally {
            val restoreInterrupt = Thread.interrupted()
            try {
                scheduleAcquireCleanup(run, pendingKill, PooledSandboxDestroyReason.ACQUIRE_STALE)
            } finally {
                try {
                    endOperation(run)
                } finally {
                    if (restoreInterrupt) {
                        Thread.currentThread().interrupt()
                    }
                }
            }
        }
    }

    /**
     * Effective per-acquire cap on how many idle candidates to attempt before giving up. The
     * legacy single-shot policies always try exactly one idle; the retry policies use the
     * user-configured `maxAcquireRetries` (default 3). Kept private so we can revisit the bound
     * (e.g. add a wall-clock deadline) without changing the public policy enum.
     */
    private fun effectiveMaxIdleAttempts(policy: AcquirePolicy): Int =
        when (policy) {
            AcquirePolicy.FAIL_FAST, AcquirePolicy.DIRECT_CREATE -> 1
            AcquirePolicy.RETRY_NEXT_IDLE, AcquirePolicy.RETRY_NEXT_IDLE_THEN_CREATE ->
                config.maxAcquireRetries.coerceAtLeast(1)
        }

    /**
     * Returns whether [policy], after exhausting its idle budget (or on state-store outage),
     * should silently create a fresh sandbox instead of throwing. Mirrors the equivalent Go /
     * Python helpers so the three SDKs share one fallthrough classification.
     */
    private fun policyFallsThroughToDirectCreate(policy: AcquirePolicy): Boolean =
        policy == AcquirePolicy.DIRECT_CREATE || policy == AcquirePolicy.RETRY_NEXT_IDLE_THEN_CREATE

    /**
     * Updates the maximum idle target. In distributed mode the new value is written to the store
     * so the whole cluster (including the leader) uses it; in single-node only this process sees it.
     * This method can be called from any node. Actual replenish or shrink work is performed
     * asynchronously by the current primary during periodic reconcile.
     */
    fun resize(maxIdle: Int) {
        require(maxIdle >= 0) { "maxIdle must be >= 0" }
        ensurePoolNamespaceActive()
        stateStore.setMaxIdle(config.poolName, maxIdle)
        currentMaxIdle = maxIdle
    }

    /**
     * Takes all idle sandbox IDs from the store and terminates each sandbox (best-effort).
     * Use this to release held resources, e.g. before process exit on single-node, or to reset the idle buffer.
     * In distributed mode this is best-effort: concurrent putIdle on other nodes may add new idle during the loop.
     * For a distributed idle drain, prefer [resize] to 0 and wait for snapshots to converge before using this
     * method as a final cleanup pass.
     * If the pool is not running, a temporary [SandboxManager] is created on demand so remote idle sandboxes can
     * still be killed. Failure to create that manager does not prevent draining idle IDs from the store.
     *
     * @return Number of idle sandboxes that were taken from the store and scheduled for best-effort kill.
     */
    fun releaseAllIdle(): Int {
        val poolName = config.poolName
        var count = 0
        var temporaryManager: SandboxManager? = null
        var killUnavailableLogged = false
        try {
            while (true) {
                val sandboxId = stateStore.tryTakeIdle(poolName) ?: break
                count++
                try {
                    val manager =
                        sandboxManager ?: temporaryManager ?: try {
                            createSandboxManager().also { temporaryManager = it }
                        } catch (e: Exception) {
                            if (!killUnavailableLogged) {
                                logger.warn(
                                    "releaseAllIdle: failed to create sandbox manager; draining idle ids without remote kill: " +
                                        "pool_name={} error={}",
                                    poolName,
                                    e.message,
                                )
                                killUnavailableLogged = true
                            }
                            null
                        }
                    if (manager == null) {
                        notifier.skipped(config.poolName, sandboxId, PooledSandboxDestroyReason.RELEASE_ALL_IDLE)
                        continue
                    }
                    notifier.kill(
                        config.poolName,
                        sandboxId,
                        PooledSandboxDestroyReason.RELEASE_ALL_IDLE,
                    ) { manager.killSandbox(sandboxId) }
                } catch (e: Exception) {
                    logger.warn(
                        "releaseAllIdle: failed to kill sandbox (best-effort): pool_name={} sandbox_id={} error={}",
                        poolName,
                        sandboxId,
                        e.message,
                    )
                }
            }
        } finally {
            temporaryManager?.close()
        }
        if (count > 0) {
            logger.info("releaseAllIdle: released {} idle sandbox(es): pool_name={}", count, poolName)
        }
        return count
    }

    /**
     * Takes all idle sandbox IDs from the store and terminates them with bounded concurrency.
     * This method blocks until every ID taken from the store has received a best-effort kill attempt.
     *
     * @param concurrency Maximum number of concurrent kill requests. Must be positive.
     * @return Number of idle sandboxes taken from the store.
     */
    fun releaseAllIdle(concurrency: Int): Int {
        require(concurrency > 0) { "concurrency must be positive" }
        val poolName = config.poolName
        val sandboxIds = mutableListOf<String>()
        var drainFailure: Exception? = null
        var temporaryManager: SandboxManager? = null
        try {
            while (true) {
                val sandboxId =
                    try {
                        stateStore.tryTakeIdle(poolName)
                    } catch (e: Exception) {
                        drainFailure = e
                        break
                    } ?: break
                sandboxIds.add(sandboxId)
            }

            if (sandboxIds.isNotEmpty()) {
                val manager =
                    sandboxManager ?: try {
                        createSandboxManager().also { temporaryManager = it }
                    } catch (e: Exception) {
                        logger.warn(
                            "releaseAllIdle(concurrency): failed to create sandbox manager; " +
                                "draining idle ids without remote kill: " +
                                "pool_name={} error={}",
                            poolName,
                            e.message,
                        )
                        null
                    }
                if (manager == null) {
                    sandboxIds.forEach { notifier.skipped(config.poolName, it, PooledSandboxDestroyReason.RELEASE_ALL_IDLE) }
                } else {
                    val threadIndex = AtomicInteger()
                    val executor =
                        Executors.newFixedThreadPool(minOf(concurrency, sandboxIds.size)) { runnable ->
                            Thread(
                                runnable,
                                "sandbox-pool-release-$poolName-${threadIndex.incrementAndGet()}",
                            ).apply { isDaemon = true }
                        }
                    try {
                        sandboxIds.forEach { sandboxId ->
                            executor.submit {
                                try {
                                    notifier.kill(
                                        config.poolName,
                                        sandboxId,
                                        PooledSandboxDestroyReason.RELEASE_ALL_IDLE,
                                    ) { manager.killSandbox(sandboxId) }
                                } catch (e: Exception) {
                                    logger.warn(
                                        "releaseAllIdle(concurrency): failed to kill sandbox (best-effort): " +
                                            "pool_name={} sandbox_id={} error={}",
                                        poolName,
                                        sandboxId,
                                        e.message,
                                    )
                                }
                            }
                        }
                    } finally {
                        executor.shutdown()
                        var interrupted = false
                        while (!executor.isTerminated) {
                            try {
                                executor.awaitTermination(Long.MAX_VALUE, TimeUnit.NANOSECONDS)
                            } catch (_: InterruptedException) {
                                interrupted = true
                            }
                        }
                        if (interrupted) {
                            Thread.currentThread().interrupt()
                        }
                    }
                }
            }
        } finally {
            temporaryManager?.close()
        }
        drainFailure?.let { throw it }
        if (sandboxIds.isNotEmpty()) {
            logger.info(
                "releaseAllIdle(concurrency): released {} idle sandbox(es): pool_name={}",
                sandboxIds.size,
                poolName,
            )
        }
        return sandboxIds.size
    }

    /**
     * Returns a point-in-time snapshot of pool state for observability.
     */
    fun snapshot(): PoolSnapshot {
        val lifecycleState = lifecycleState.get()
        val state =
            when (lifecycleState) {
                LifecycleState.NOT_STARTED,
                LifecycleState.STOPPED,
                -> PoolState.STOPPED
                LifecycleState.DRAINING -> PoolState.DRAINING
                else -> reconcileState.state
            }
        val counters = stateStore.snapshotCounters(config.poolName)
        return PoolSnapshot(
            state = state,
            lifecycleState = lifecycleState.toPublicState(),
            idleCount = counters.idleCount,
            maxIdle = resolveMaxIdle(),
            failureCount = reconcileState.failureCount,
            backoffActive = false,
            lastError = reconcileState.lastError,
            inFlightOperations = currentRun?.inFlightOperations?.get() ?: 0,
        )
    }

    /**
     * Returns a point-in-time snapshot of idle entries visible from the backing state store for this pool.
     */
    fun snapshotIdleEntries(): List<IdleEntry> {
        return stateStore.snapshotIdleEntries(config.poolName)
    }

    /**
     * Stops pool replenish workers. If [graceful] is true, transitions to DRAINING, stops reconcile worker,
     * prevents future reconcile ticks without interrupting the current tick, and waits until local in-flight
     * operations complete or [PoolConfig.drainTimeout] elapses before STOPPED.
     * acquire() is rejected while pool is not RUNNING. If [graceful] is false, stops immediately.
     */
    @Synchronized
    @JvmOverloads
    fun shutdown(graceful: Boolean = true) {
        if (lifecycleState.get() == LifecycleState.STOPPED) return
        val run = currentRun
        run?.warmupSubmissionsOpen?.set(false)
        if (!graceful) {
            lifecycleState.set(LifecycleState.STOPPED)
            stopReconcile()
            closeProvider()
            logger.info("Pool stopped (non-graceful): pool_name={} state={}", config.poolName, LifecycleState.STOPPED)
            return
        }
        lifecycleState.set(LifecycleState.DRAINING)
        var drained = false
        try {
            beginGracefulReconcileStop()
            drained = awaitInFlightDrain(run, config.drainTimeout)
            if (!drained) {
                logger.warn(
                    "Pool graceful shutdown timed out waiting in-flight operations: pool_name={} in_flight={} timeout_ms={}",
                    config.poolName,
                    run?.inFlightOperations?.get() ?: 0,
                    config.drainTimeout.toMillis(),
                )
            }
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
            logger.warn("Pool graceful shutdown interrupted during drain: pool_name={}", config.poolName)
        } finally {
            if (drained) {
                completeGracefulReconcileStop()
            } else {
                lifecycleState.set(LifecycleState.STOPPED)
                forceStopReconcileAfterGracefulDrain()
            }
            lifecycleState.set(LifecycleState.STOPPED)
            closeProvider()
            logger.info("Pool stopped (graceful): pool_name={} state={}", config.poolName, LifecycleState.STOPPED)
        }
    }

    /**
     * Waits up to [timeout] for this pool's queued and running destroyer callbacks to finish.
     * Call after stopping the operations that discard sandboxes, such as [releaseAllIdle] and
     * [shutdown]. This waits for submitted callbacks. Remote cleanup still running after a forced
     * stop can submit callbacks later. A zero timeout checks for pending callbacks without waiting.
     *
     * @return True when no callbacks are pending, or false if the timeout elapsed.
     * @throws InterruptedException if interrupted while waiting.
     */
    @Throws(InterruptedException::class)
    fun awaitSandboxDestroyerCallbacks(timeout: Duration): Boolean = notifier.awaitCallbacks(timeout)

    private fun resolveMaxIdle(): Int = stateStore.getMaxIdle(config.poolName) ?: currentMaxIdle

    private fun ensureAcquireRunActive(
        run: RunContext,
        sandbox: Sandbox? = null,
    ) {
        if (isCurrentRun(run) && lifecycleState.get() == LifecycleState.RUNNING) return

        val state = lifecycleState.get()
        val failure =
            try {
                throwIfPoolNamespaceDestroyed()
                PoolNotRunningException(
                    "Cannot acquire after pool run ${run.generation} was retired; current state is $state",
                )
            } catch (t: Throwable) {
                t
            }
        sandbox?.let { disposeSandboxAfterAcquireFailure(it, failure) }
        throw failure
    }

    private fun discardAcquireCandidate(
        run: RunContext,
        sandboxId: String,
        failure: Throwable,
    ) {
        try {
            stateStore.removeIdle(config.poolName, sandboxId)
        } catch (cleanupFailure: Throwable) {
            if (cleanupFailure !== failure) {
                failure.addSuppressed(cleanupFailure)
            }
        }
        val reason =
            if (failure is PoolDestroyedException || failure.isCausedByInterruption() || failure !is Exception) {
                PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
            } else {
                PooledSandboxDestroyReason.ACQUIRE_UNHEALTHY
            }
        scheduleAcquireCleanup(run, listOf(sandboxId), reason)
    }

    private fun scheduleAcquireCleanup(
        run: RunContext,
        sandboxIds: List<String>,
        reason: PooledSandboxDestroyReason,
    ) {
        scheduleKillDiscardedAlive(
            config.poolName,
            sandboxIds,
            reason = reason,
            executor = run.warmupExecutor,
            run = run,
        )
    }

    private fun disposeSandboxAfterAcquireFailure(
        sandbox: Sandbox,
        failure: Throwable,
    ) {
        val restoreInterrupt = Thread.interrupted() || failure.isCausedByInterruption()
        try {
            try {
                notifier.kill(config.poolName, sandbox, PooledSandboxDestroyReason.ACQUIRE_ROLLBACK)
            } catch (cleanupFailure: Throwable) {
                if (cleanupFailure !== failure) {
                    failure.addSuppressed(cleanupFailure)
                }
                logger.warn(
                    "Pool sandbox cleanup after acquire failure failed: " +
                        "pool_name={} sandbox_id={} operation=kill error={}",
                    config.poolName,
                    sandbox.id,
                    cleanupFailure.message,
                )
            }
            try {
                sandbox.close()
            } catch (cleanupFailure: Throwable) {
                if (cleanupFailure !== failure) {
                    failure.addSuppressed(cleanupFailure)
                }
                logger.warn(
                    "Pool sandbox cleanup after acquire failure failed: " +
                        "pool_name={} sandbox_id={} operation=close error={}",
                    config.poolName,
                    sandbox.id,
                    cleanupFailure.message,
                )
            }
        } finally {
            if (restoreInterrupt) {
                Thread.currentThread().interrupt()
            }
        }
    }

    /**
     * Offload [killDiscardedAlive] to the warmup executor so the caller does not block on the
     * kill RPCs. Falls back to inline execution when no executor is available (e.g. the pool is
     * shutting down) — better to slow the caller than to drop the cleanup entirely.
     */
    private fun scheduleKillDiscardedAlive(
        poolName: String,
        sandboxIds: List<String>,
        reason: PooledSandboxDestroyReason,
        executor: ExecutorService? = warmupExecutor,
        run: RunContext? = currentRun,
    ) {
        if (sandboxIds.isEmpty()) return
        val cleanupTask = TrackedCleanupTask(poolName, sandboxIds.toList(), reason, run)
        if (executor == null) {
            cleanupTask.run()
            return
        }
        try {
            // execute() deliberately preserves the task identity in ThreadPoolExecutor's queue.
            // shutdownNow() can then return this exact task so its drain count is completed even
            // when the cleanup never starts.
            executor.execute(cleanupTask)
        } catch (e: Exception) {
            // Executor may reject if the pool is mid-shutdown; fall back to inline kill.
            logger.debug(
                "Discarded-alive kill submit rejected, running inline: pool_name={} count={} error={}",
                poolName,
                sandboxIds.size,
                e.message,
            )
            cleanupTask.run()
        }
    }

    private inner class TrackedCleanupTask(
        private val poolName: String,
        private val sandboxIds: List<String>,
        private val reason: PooledSandboxDestroyReason,
        private val run: RunContext?,
    ) : Runnable {
        private val completed = AtomicBoolean(false)

        init {
            run?.let { beginOperation(it) }
        }

        override fun run() {
            try {
                killDiscardedAlive(poolName, sandboxIds, reason)
            } finally {
                complete()
            }
        }

        fun completeIfDropped() {
            sandboxIds.forEach { notifier.skipped(config.poolName, it, reason) }
            complete()
        }

        private fun complete() {
            if (completed.compareAndSet(false, true)) {
                run?.let { endOperation(it) }
            }
        }
    }

    private fun completeDroppedTasks(dropped: List<Runnable>) {
        dropped.forEach { task ->
            when (task) {
                is TrackedCleanupTask -> task.completeIfDropped()
                is TrackedWarmupTask -> task.completeCancelled(WarmupReason.POOL_STOPPED)
            }
        }
    }

    /**
     * Best-effort terminate sandboxes the store dropped because their remaining TTL fell below
     * `acquireMinRemainingTtl`. The store has already removed them from idle membership; without
     * this kill they would linger on the server until their TTL elapses, exceeding the intended
     * pool size during the gap.
     *
     * Failures are logged and swallowed: the caller's primary outcome (acquire/reconcile) must
     * not be impacted by a janitor failure.
     */
    private fun killDiscardedAlive(
        poolName: String,
        sandboxIds: List<String>,
        reason: PooledSandboxDestroyReason,
    ) {
        if (sandboxIds.isEmpty()) return
        var temporaryManager: SandboxManager? = null
        val manager =
            sandboxManager ?: try {
                createSandboxManager().also { temporaryManager = it }
            } catch (e: Exception) {
                logger.warn(
                    "Failed to create manager for discarded sandbox cleanup: " +
                        "pool_name={} count={} source={} error={}",
                    poolName,
                    sandboxIds.size,
                    reason,
                    e.message,
                )
                sandboxIds.forEach { notifier.skipped(config.poolName, it, reason) }
                return
            }
        try {
            for (sandboxId in sandboxIds) {
                try {
                    notifier.kill(config.poolName, sandboxId, reason) { manager.killSandbox(sandboxId) }
                    logger.debug(
                        "Killed discarded sandbox: pool_name={} sandbox_id={} source={}",
                        poolName,
                        sandboxId,
                        reason,
                    )
                } catch (e: Exception) {
                    logger.warn(
                        "Failed to kill discarded sandbox (best-effort, will expire server-side): " +
                            "pool_name={} sandbox_id={} source={} error={}",
                        poolName,
                        sandboxId,
                        reason,
                        e.message,
                    )
                }
            }
        } finally {
            try {
                temporaryManager?.close()
            } catch (e: Exception) {
                logger.warn(
                    "Failed to close temporary manager after discarded sandbox cleanup: " +
                        "pool_name={} source={} error={}",
                    poolName,
                    reason,
                    e.message,
                )
            }
        }
    }

    private fun createSandboxManager(): SandboxManager = sandboxManagerFactory(connectionConfig.copyWithoutConnectionPool())

    private fun createExecutorMaxSize(): Int = ceil(config.warmupCreateQps * CREATE_EXECUTOR_HEADROOM).toInt()

    private fun createElasticExecutor(
        maximumPoolSize: Int,
        role: String,
    ): ThreadPoolExecutor =
        ThreadPoolExecutor(
            0,
            maximumPoolSize.coerceAtLeast(1),
            EXECUTOR_KEEP_ALIVE_SECONDS,
            TimeUnit.SECONDS,
            SynchronousQueue(),
            { runnable ->
                Thread(runnable, "sandbox-pool-$role-${config.poolName}").apply { isDaemon = true }
            },
            ThreadPoolExecutor.AbortPolicy(),
        )

    private fun createCancellationCleanupExecutor(): ThreadPoolExecutor =
        ThreadPoolExecutor(
            CANCELLATION_CLEANUP_CONCURRENCY,
            CANCELLATION_CLEANUP_CONCURRENCY,
            EXECUTOR_KEEP_ALIVE_SECONDS,
            TimeUnit.SECONDS,
            ArrayBlockingQueue(CANCELLATION_CLEANUP_QUEUE_CAPACITY),
            { runnable ->
                Thread(runnable, "sandbox-pool-cancel-cleanup-${config.poolName}").apply { isDaemon = true }
            },
            ThreadPoolExecutor.AbortPolicy(),
        ).apply {
            // Core threads are still created lazily on first submission, then released when idle.
            // Do not shut this executor down with the main run executors: an uncooperative warmup
            // worker may observe retirement and submit its cleanup after forced shutdown returns.
            // Once those late tasks finish, no live thread retains the retired run or this executor.
            allowCoreThreadTimeOut(true)
        }

    private fun runReconcileTick(run: RunContext) {
        if (!isCurrentRun(run) || lifecycleState.get() != LifecycleState.RUNNING) return
        if (!isPoolNamespaceActive()) {
            logger.info("Pool namespace is destroyed; stopping local pool: pool_name={}", config.poolName)
            stopAfterNamespaceDestroyed()
            return
        }
        beginOperation(run)
        try {
            if (!isCurrentRun(run) || lifecycleState.get() != LifecycleState.RUNNING) return
            if (!isPoolNamespaceActive()) return
            val reconcileConfig = config.withMaxIdle(resolveMaxIdle())
            try {
                val primaryOwned =
                    PoolReconciler.runReconcileTick(
                        config = reconcileConfig,
                        stateStore = stateStore,
                        onDiscardSandbox = { sandboxId, reason ->
                            scheduleKillDiscardedAlive(
                                config.poolName,
                                listOf(sandboxId),
                                reason = reason,
                                executor = run.warmupExecutor,
                                run = run,
                            )
                        },
                        onPrimaryAcquired = { markPrimaryAcquired(run) },
                        warmingCount = run.warmingCount.get(),
                        submitWarmups = { count -> submitWarmups(run, count) },
                    )
                if (!primaryOwned) markPrimaryLost(run)
                if (primaryOwned) {
                    try {
                        maybeLogPoolSummary(run)
                    } catch (_: Throwable) {
                        // Observability must not fail reconcile or surrender the primary lock.
                    }
                }
            } catch (e: Exception) {
                markPrimaryLost(run)
                throw e
            }
        } finally {
            endOperation(run)
        }
    }

    /**
     * Emits an O(1) leader-side warmup summary without adding a scheduler or scanning the delay
     * queue. The existing reconcile thread calls this method; all task-stage and outcome values
     * come from atomic counters maintained on transitions and terminal completion.
     */
    private fun maybeLogPoolSummary(run: RunContext) {
        if (!isCurrentRun(run) || !run.primaryOwned.get()) return
        val now = System.nanoTime()
        val due = run.nextSummaryNanos.get()
        if (now < due || !run.nextSummaryNanos.compareAndSet(due, saturatedAdd(now, POOL_SUMMARY_INTERVAL_NANOS))) {
            return
        }

        val admissions = counterDelta(run.admissionCount.sum(), run.lastAdmissionCount)
        val terminalDeltas =
            LongArray(WarmupResult.entries.size) { index ->
                counterDelta(run.terminalCounts[index].sum(), run.lastTerminalCounts, index)
            }
        val reasonDeltas =
            LongArray(WarmupReason.entries.size) { index ->
                counterDelta(run.reasonCounts[index].sum(), run.lastReasonCounts, index)
            }
        val dispatchRejections =
            counterDelta(run.dispatchRejectionCount.sum(), run.lastDispatchRejectionCount)
        val healthCompletions =
            counterDelta(run.healthStageCompletionCount.sum(), run.lastHealthStageCompletionCount)
        val healthFalseResults =
            counterDelta(run.healthFalseCount.sum(), run.lastHealthFalseCount)
        val healthExceptions =
            counterDelta(run.healthExceptionCount.sum(), run.lastHealthExceptionCount)
        val schedulerDelayNanos =
            counterDelta(run.healthSchedulerDelayNanos.sum(), run.lastHealthSchedulerDelayNanos)

        val warming = run.warmingCount.get()
        val eventCount = admissions + terminalDeltas.sum() + dispatchRejections
        if (warming == 0 && eventCount == 0L) return

        val idleCount =
            try {
                stateStore.snapshotCounters(config.poolName).idleCount
            } catch (failure: Exception) {
                logger.debug(
                    "Pool warmup summary idle snapshot failed: pool_name={} error={}",
                    config.poolName,
                    failure.message,
                )
                -1
            }
        val createPool = run.createExecutor as? ThreadPoolExecutor
        val warmupPool = run.warmupExecutor as? ThreadPoolExecutor
        val averageSchedulerDelayMs =
            if (healthCompletions == 0L) 0.0 else schedulerDelayNanos.toDouble() / healthCompletions / 1_000_000.0
        logger.info(
            "Pool warmup summary: pool_name={} run={} snapshot_consistency=eventual " +
                "idle_snapshot={} inflight_current={} delay_queue_size={} " +
                "stage_create_approx={} stage_readiness_approx={} stage_prepare_approx={} " +
                "stage_post_prepare_readiness_approx={} stage_renew_approx={} stage_commit_approx={} " +
                "create_executor_active_approx={} create_executor_max={} warmup_executor_active_approx={} " +
                "warmup_executor_max={} admission_attempts_delta={} success_delta={} failure_delta={} " +
                "dropped_delta={} cancelled_delta={} create_executor_rejected_delta={} create_failed_delta={} " +
                "readiness_timeout_delta={} prepare_failed_delta={} post_prepare_readiness_timeout_delta={} " +
                "renew_failed_delta={} commit_failed_delta={} primary_lock_lost_delta={} stale_run_delta={} " +
                "run_retired_delta={} pool_stopped_delta={} interrupted_delta={} unexpected_failure_delta={} " +
                "dispatch_rejection_attempts_delta={} health_check_false_results_delta={} " +
                "health_check_exceptions_delta={} health_stage_scheduler_delay_avg_ms={}",
            config.poolName,
            run.generation,
            idleCount,
            warming,
            run.delayQueue.size,
            run.stageCounts.get(WarmupStage.CREATE.ordinal),
            run.stageCounts.get(WarmupStage.READINESS.ordinal),
            run.stageCounts.get(WarmupStage.PREPARE.ordinal),
            run.stageCounts.get(WarmupStage.POST_PREPARE_READINESS.ordinal),
            run.stageCounts.get(WarmupStage.RENEW.ordinal),
            run.stageCounts.get(WarmupStage.COMMIT.ordinal),
            createPool?.activeCount ?: -1,
            createPool?.maximumPoolSize ?: -1,
            warmupPool?.activeCount ?: -1,
            warmupPool?.maximumPoolSize ?: -1,
            admissions,
            terminalDeltas[WarmupResult.SUCCESS.ordinal],
            terminalDeltas[WarmupResult.FAILURE.ordinal],
            terminalDeltas[WarmupResult.DROPPED.ordinal],
            terminalDeltas[WarmupResult.CANCELLED.ordinal],
            reasonDeltas[WarmupReason.CREATE_EXECUTOR_REJECTED.ordinal],
            reasonDeltas[WarmupReason.CREATE_FAILED.ordinal],
            reasonDeltas[WarmupReason.READINESS_TIMEOUT.ordinal],
            reasonDeltas[WarmupReason.PREPARE_FAILED.ordinal],
            reasonDeltas[WarmupReason.POST_PREPARE_READINESS_TIMEOUT.ordinal],
            reasonDeltas[WarmupReason.RENEW_FAILED.ordinal],
            reasonDeltas[WarmupReason.COMMIT_FAILED.ordinal],
            reasonDeltas[WarmupReason.PRIMARY_LOCK_LOST.ordinal],
            reasonDeltas[WarmupReason.STALE_RUN.ordinal],
            reasonDeltas[WarmupReason.RUN_RETIRED.ordinal],
            reasonDeltas[WarmupReason.POOL_STOPPED.ordinal],
            reasonDeltas[WarmupReason.INTERRUPTED.ordinal],
            reasonDeltas[WarmupReason.UNEXPECTED_FAILURE.ordinal],
            dispatchRejections,
            healthFalseResults,
            healthExceptions,
            averageSchedulerDelayMs,
        )
    }

    private fun counterDelta(
        current: Long,
        previous: AtomicLong,
    ): Long = (current - previous.getAndSet(current)).coerceAtLeast(0L)

    private fun counterDelta(
        current: Long,
        previous: AtomicLongArray,
        index: Int,
    ): Long = (current - previous.getAndSet(index, current)).coerceAtLeast(0L)

    private fun runPrimaryHeartbeat(run: RunContext) {
        if (!isCurrentRun(run)) return
        val state = lifecycleState.get()
        if (state != LifecycleState.RUNNING && state != LifecycleState.DRAINING) return
        if (!run.primaryOwned.get()) return
        val renewed =
            stateStore.renewPrimaryLock(
                config.poolName,
                config.ownerId,
                config.primaryLockTtl,
            )
        if (!renewed) {
            markPrimaryLost(run)
            logger.trace(
                "Pool primary heartbeat skipped (not current owner): pool_name={} owner_id={}",
                config.poolName,
                config.ownerId,
            )
        }
    }

    private fun markPrimaryAcquired(run: RunContext) {
        if (run.primaryOwned.compareAndSet(false, true)) {
            run.leaderEpoch.incrementAndGet()
        }
    }

    private fun markPrimaryLost(run: RunContext) {
        if (!run.primaryOwned.compareAndSet(true, false)) return
        run.leaderEpoch.incrementAndGet()
        val cancellation = Runnable { cancelDelayedWarmups(run, WarmupReason.PRIMARY_LOCK_LOST) }
        try {
            run.scheduler.execute(cancellation)
        } catch (_: RejectedExecutionException) {
            cancellation.run()
        }
    }

    private fun cancelDelayedWarmups(
        run: RunContext,
        reason: WarmupReason,
    ) {
        val sandboxIds = mutableListOf<String>()
        run.delayQueue.toList().forEach { task ->
            if (run.delayQueue.remove(task)) {
                task.completeCancelledLocally(reason)?.let(sandboxIds::add)
            }
        }
        scheduleCancelledWarmupCleanup(run, sandboxIds, cleanupSource(reason))
    }

    /**
     * Remote termination is deliberately detached from warmup cancellation. Cancellation may run
     * on the shutdown caller or the single reconcile scheduler and must only perform bounded local
     * work. Rejection never falls back to inline execution: the sandbox will expire server-side.
     */
    private fun scheduleCancelledWarmupCleanup(
        run: RunContext,
        sandboxIds: List<String>,
        source: String,
    ) {
        if (sandboxIds.isEmpty()) return
        val chunkSize = ceil(sandboxIds.size.toDouble() / CANCELLATION_CLEANUP_CONCURRENCY).toInt()
        sandboxIds.chunked(chunkSize.coerceAtLeast(1)).forEach { chunk ->
            try {
                run.cancellationCleanupExecutor.execute {
                    killCancelledWarmups(chunk, source)
                }
            } catch (e: RejectedExecutionException) {
                chunk.forEach { notifier.skipped(config.poolName, it, PooledSandboxDestroyReason.WARMUP_ROLLBACK) }
                logger.warn(
                    "Cancelled warmup cleanup rejected (best-effort, will expire server-side): " +
                        "pool_name={} count={} source={} error={}",
                    config.poolName,
                    chunk.size,
                    source,
                    e.message,
                )
            }
        }
    }

    /** Uses an independent manager because the pool-owned manager may close during shutdown. */
    private fun killCancelledWarmups(
        sandboxIds: List<String>,
        source: String,
    ) {
        val manager =
            try {
                createSandboxManager()
            } catch (e: Exception) {
                logger.warn(
                    "Failed to create manager for cancelled warmup cleanup: " +
                        "pool_name={} count={} source={} error={}",
                    config.poolName,
                    sandboxIds.size,
                    source,
                    e.message,
                )
                sandboxIds.forEach { notifier.skipped(config.poolName, it, PooledSandboxDestroyReason.WARMUP_ROLLBACK) }
                return
            }
        try {
            sandboxIds.forEach { sandboxId ->
                try {
                    notifier.kill(config.poolName, sandboxId, PooledSandboxDestroyReason.WARMUP_ROLLBACK) { manager.killSandbox(sandboxId) }
                    logger.debug(
                        "Killed cancelled warmup sandbox: pool_name={} sandbox_id={} source={}",
                        config.poolName,
                        sandboxId,
                        source,
                    )
                } catch (e: Exception) {
                    logger.warn(
                        "Failed to kill cancelled warmup sandbox (best-effort, will expire server-side): " +
                            "pool_name={} sandbox_id={} source={} error={}",
                        config.poolName,
                        sandboxId,
                        source,
                        e.message,
                    )
                }
            }
        } finally {
            try {
                manager.close()
            } catch (e: Exception) {
                logger.warn(
                    "Failed to close manager after cancelled warmup cleanup: " +
                        "pool_name={} source={} error={}",
                    config.poolName,
                    source,
                    e.message,
                )
            }
        }
    }

    private fun submitWarmups(
        run: RunContext,
        count: Int,
    ) {
        repeat(count) {
            if (!isCurrentRun(run) ||
                lifecycleState.get() != LifecycleState.RUNNING ||
                !run.warmupSubmissionsOpen.get()
            ) {
                return
            }
            val task = TrackedWarmupTask(run, run.leaderEpoch.get(), submittedEpochNanos())
            try {
                run.createExecutor.execute(task)
            } catch (e: Exception) {
                logger.debug(
                    "Pool warmup create submit rejected: pool_name={} error={}",
                    config.poolName,
                    e.message,
                )
                task.completeAdmissionRejected(e)
                return
            }
        }
    }

    /**
     * Epoch-based submission timestamp (OpenTelemetry start timestamps are
     * wall-clock, not monotonic). Used to backdate the warmup root span so the
     * queue-wait window is part of the trace.
     */
    private fun submittedEpochNanos(): Long = System.currentTimeMillis() * 1_000_000L

    private inner class TrackedWarmupTask(
        private val run: RunContext,
        private val leaderEpoch: Long,
        private val submittedEpochNanos: Long,
    ) : Runnable, Delayed {
        private val completed = AtomicBoolean(false)
        private val startedNanos = System.nanoTime()
        private var sandbox: Sandbox? = null
        private val trace: WarmupTrace? =
            poolTracer.startWarmupRoot(
                poolName = config.poolName,
                ownerId = config.ownerId,
                runGeneration = run.generation,
                leaderEpoch = leaderEpoch,
                submittedEpochNanos = submittedEpochNanos,
            )

        @Volatile
        private var stage: WarmupStage = WarmupStage.CREATE

        @Volatile
        private var dueNanos: Long = 0L

        private var stageDeadlineNanos: Long = 0L
        private var finalAttempt: Boolean = false
        private var preparerExecuted: Boolean = false
        private var localResourcesClosed: Boolean = false
        private var lastHealthCheckError: Throwable? = null
        private var healthStageStartedEpochNanos: Long = 0L
        private var healthAttemptCount: Long = 0L
        private var healthFalseCount: Long = 0L
        private var healthExceptionCount: Long = 0L
        private var healthSchedulerDelayNanos: Long = 0L
        private var healthSummaryPending: Boolean = false
        private var stageCounted: Boolean = true

        init {
            run.warmingCount.incrementAndGet()
            run.stageCounts.incrementAndGet(WarmupStage.CREATE.ordinal)
            run.admissionCount.increment()
            run.activeWarmups.add(this)
            beginOperation(run)
        }

        override fun run() {
            if (!canAdvance()) {
                completeCancelled(currentCancellationReason())
                return
            }
            try {
                val created = withTrace { poolTracer.withPhaseSpan(PoolTracer.WARMUP_CREATE_SPAN) { buildWarmupSandbox() } }
                sandbox = created
                if (!canAdvance()) {
                    completeCancelled(currentCancellationReason())
                    return
                }
                val now = System.nanoTime()
                if (config.warmupSkipHealthCheck) {
                    transitionTo(WarmupStage.PREPARE)
                    scheduleAt(now)
                } else {
                    transitionTo(WarmupStage.READINESS)
                    beginHealthStage()
                    stageDeadlineNanos = saturatedAdd(now, config.warmupReadyTimeout.toNanos())
                    val requestedFirstCheck = saturatedAdd(now, config.warmupHealthCheckInitialDelay.toNanos())
                    finalAttempt = requestedFirstCheck >= stageDeadlineNanos
                    scheduleAt(minOf(requestedFirstCheck, stageDeadlineNanos))
                }
            } catch (failure: Throwable) {
                completeFailure(failure)
            }
        }

        fun completeAdmissionRejected(failure: Throwable) {
            completeDropped(WarmupStage.ADMISSION, WarmupReason.CREATE_EXECUTOR_REJECTED, failure)
        }

        fun processDue() {
            if (completed.get()) return
            recordHealthSchedulerDelay()
            if (!canAdvance()) {
                completeCancelled(currentCancellationReason())
                return
            }
            try {
                withTrace { advanceStages() }
            } catch (failure: Throwable) {
                if (failure.isCausedByInterruption() || Thread.currentThread().isInterrupted) {
                    Thread.currentThread().interrupt()
                    completeCancelled(WarmupReason.INTERRUPTED)
                } else {
                    completeFailure(failure)
                }
            }
        }

        fun rescheduleAfterRejection() {
            scheduleAt(saturatedAdd(System.nanoTime(), DISPATCH_REJECTION_RETRY_NANOS))
        }

        private fun advanceStages() {
            while (!completed.get()) {
                if (!canAdvance()) {
                    completeCancelled(currentCancellationReason())
                    return
                }
                when (stage) {
                    WarmupStage.ADMISSION -> error("Admission stage cannot run on post-create executor")
                    WarmupStage.CREATE -> error("Create task cannot run on post-create executor")
                    WarmupStage.READINESS -> {
                        if (!runHealthCheck(HealthStage.READINESS)) return
                        transitionTo(WarmupStage.PREPARE)
                    }
                    WarmupStage.PREPARE -> {
                        if (!preparerExecuted) {
                            preparerExecuted = true
                            poolTracer.withPhaseSpan(PoolTracer.WARMUP_PREPARE_SPAN) {
                                config.warmupSandboxPreparer?.prepare(requireSandbox())
                            }
                        }
                        if (config.warmupPostPrepareHealthCheck == null) {
                            transitionTo(WarmupStage.RENEW)
                        } else {
                            val now = System.nanoTime()
                            transitionTo(WarmupStage.POST_PREPARE_READINESS)
                            beginHealthStage()
                            stageDeadlineNanos =
                                saturatedAdd(now, config.warmupPostPrepareHealthCheckTimeout.toNanos())
                            finalAttempt = false
                            lastHealthCheckError = null
                        }
                    }
                    WarmupStage.POST_PREPARE_READINESS -> {
                        if (!runHealthCheck(HealthStage.POST_PREPARE)) return
                        transitionTo(WarmupStage.RENEW)
                    }
                    WarmupStage.RENEW -> {
                        val current = requireSandbox()
                        poolTracer.withPhaseSpan(PoolTracer.WARMUP_RENEW_SPAN) {
                            current.renew(config.idleTimeout)
                        }
                        val sandboxId = current.id
                        current.close()
                        localResourcesClosed = true
                        transitionTo(WarmupStage.COMMIT)
                        val commitFailure =
                            poolTracer.withOutcomePhaseSpan(
                                PoolTracer.WARMUP_COMMIT_SPAN,
                                outcome = { failure ->
                                    failure?.let {
                                        WarmupTerminalOutcome(
                                            stage = WarmupStage.COMMIT,
                                            result = WarmupResult.DROPPED,
                                            reason = it.reason,
                                            error = it.error,
                                            sandboxId = sandboxId,
                                        )
                                    }
                                },
                            ) {
                                commitWarmupSandbox(run, leaderEpoch, sandboxId)
                            }
                        if (commitFailure == null) {
                            completeSuccess(sandboxId)
                        } else {
                            scheduleKillDiscardedAlive(
                                config.poolName,
                                listOf(sandboxId),
                                reason = PooledSandboxDestroyReason.WARMUP_ROLLBACK,
                                executor = run.warmupExecutor,
                                run = run,
                            )
                            completeDropped(WarmupStage.COMMIT, commitFailure.reason, commitFailure.error)
                        }
                        return
                    }
                    WarmupStage.COMMIT -> error("Commit stage cannot be re-entered")
                }
            }
        }

        private fun runHealthCheck(healthStage: HealthStage): Boolean {
            val current = requireSandbox()
            val isFinalAttempt = finalAttempt || System.nanoTime() >= stageDeadlineNanos
            healthAttemptCount++
            val healthy =
                try {
                    val result =
                        when (healthStage) {
                            HealthStage.READINESS -> config.warmupHealthCheck?.invoke(current) ?: current.ping()
                            HealthStage.POST_PREPARE ->
                                requireNotNull(config.warmupPostPrepareHealthCheck).invoke(current)
                        }
                    if (!result) healthFalseCount++
                    result
                } catch (failure: Throwable) {
                    if (failure.isCausedByInterruption() || Thread.currentThread().isInterrupted) throw failure
                    lastHealthCheckError = failure
                    healthExceptionCount++
                    false
                }
            if (healthy) {
                endHealthStage(WarmupResult.SUCCESS)
                return true
            }
            if (isFinalAttempt) {
                val stageName = if (healthStage == HealthStage.READINESS) "readiness" else "post-prepare health check"
                val detail = lastHealthCheckError?.message?.let { "; last error: $it" }.orEmpty()
                val timeout = SandboxReadyTimeoutException("Pool warmup $stageName timed out$detail", lastHealthCheckError)
                endHealthStage(WarmupResult.FAILURE, lastHealthCheckError ?: timeout)
                throw timeout
            }
            val completedAt = System.nanoTime()
            val requestedNext = saturatedAdd(completedAt, config.warmupHealthCheckPollingInterval.toNanos())
            finalAttempt = requestedNext >= stageDeadlineNanos
            scheduleAt(minOf(requestedNext, stageDeadlineNanos))
            return false
        }

        private fun beginHealthStage() {
            healthStageStartedEpochNanos = submittedEpochNanos()
            healthAttemptCount = 0L
            healthFalseCount = 0L
            healthExceptionCount = 0L
            lastHealthCheckError = null
            healthSchedulerDelayNanos = 0L
            healthSummaryPending = true
        }

        private fun recordHealthSchedulerDelay() {
            if (!healthSummaryPending || (stage != WarmupStage.READINESS && stage != WarmupStage.POST_PREPARE_READINESS)) {
                return
            }
            healthSchedulerDelayNanos =
                saturatedAdd(
                    healthSchedulerDelayNanos,
                    (System.nanoTime() - dueNanos).coerceAtLeast(0L),
                )
        }

        private fun endHealthStage(
            result: WarmupResult,
            error: Throwable? = null,
        ) {
            if (!healthSummaryPending) return
            healthSummaryPending = false
            val spanName =
                when (stage) {
                    WarmupStage.READINESS -> PoolTracer.WARMUP_READINESS_CHECK_SPAN
                    WarmupStage.POST_PREPARE_READINESS -> PoolTracer.WARMUP_POST_PREPARE_CHECK_SPAN
                    else -> return
                }
            trace?.endHealthStage(
                spanName = spanName,
                stage = stage,
                startEpochNanos = healthStageStartedEpochNanos,
                endEpochNanos = submittedEpochNanos(),
                attemptCount = healthAttemptCount,
                falseCount = healthFalseCount,
                exceptionCount = healthExceptionCount,
                schedulerDelayNanos = healthSchedulerDelayNanos,
                result = result,
                error = error,
            )
            run.healthStageCompletionCount.increment()
            run.healthFalseCount.add(healthFalseCount)
            run.healthExceptionCount.add(healthExceptionCount)
            run.healthSchedulerDelayNanos.add(healthSchedulerDelayNanos)
        }

        private fun scheduleAt(nextDueNanos: Long) {
            if (completed.get()) return
            dueNanos = nextDueNanos
            if (!canAdvance()) {
                completeCancelled(currentCancellationReason())
                return
            }
            run.delayQueue.offer(this)
        }

        private fun completeSuccess(sandboxId: String) {
            completeTerminal(
                WarmupTerminalOutcome(
                    stage = WarmupStage.COMMIT,
                    result = WarmupResult.SUCCESS,
                    sandboxId = sandboxId,
                ),
            )
        }

        private fun completeFailure(failure: Throwable) {
            completeTerminal(
                WarmupTerminalOutcome(
                    stage = stage,
                    result = WarmupResult.FAILURE,
                    reason = failureReason(stage),
                    error = failure,
                    sandboxId = sandbox?.id,
                ),
            )
        }

        fun completeCancelled(reason: WarmupReason) {
            val sandboxId = completeCancelledLocally(reason) ?: return
            scheduleCancelledWarmupCleanup(run, listOf(sandboxId), cleanupSource(reason))
        }

        fun completeCancelledLocally(reason: WarmupReason): String? {
            val sandboxId = sandbox?.id
            return completeTerminal(
                WarmupTerminalOutcome(
                    stage = stage,
                    result = WarmupResult.CANCELLED,
                    reason = reason,
                    sandboxId = sandboxId,
                ),
            )
        }

        private fun completeDropped(
            terminalStage: WarmupStage,
            reason: WarmupReason,
            error: Throwable? = null,
        ) {
            completeTerminal(
                WarmupTerminalOutcome(
                    stage = terminalStage,
                    result = WarmupResult.DROPPED,
                    reason = reason,
                    error = error,
                    sandboxId = sandbox?.id,
                ),
            )
        }

        private fun completeTerminal(outcome: WarmupTerminalOutcome): String? {
            if (!completed.compareAndSet(false, true)) return null
            run.terminalCounts[outcome.result.ordinal].increment()
            outcome.reason?.let { run.reasonCounts[it.ordinal].increment() }
            var cleanupSandboxId: String? = null
            try {
                withTrace {
                    if (healthSummaryPending) {
                        endHealthStage(outcome.result, outcome.error)
                    }
                    when (outcome.result) {
                        WarmupResult.SUCCESS -> Unit
                        WarmupResult.FAILURE -> {
                            val failure = requireNotNull(outcome.error)
                            cleanupSandbox(failure)
                            if (isCurrentRun(run) && lifecycleState.get() == LifecycleState.RUNNING) {
                                reconcileState.recordAsyncFailure(failure.message)
                            }
                        }
                        WarmupResult.CANCELLED -> {
                            cleanupSandboxId = closeCancelledSandboxLocally()
                        }
                        WarmupResult.DROPPED -> Unit
                    }
                    trace?.end(outcome, creationSpec.imageSpec.image)
                    try {
                        logTerminalOutcome(outcome)
                    } catch (_: Throwable) {
                        // Observability must never affect warmup lifecycle completion.
                    }
                }
            } finally {
                finish()
            }
            return cleanupSandboxId
        }

        private fun logTerminalOutcome(outcome: WarmupTerminalOutcome) {
            val durationMs = TimeUnit.NANOSECONDS.toMillis((System.nanoTime() - startedNanos).coerceAtLeast(0L))
            val reason = outcome.reason?.value ?: "none"
            val message =
                "Pool warmup terminal: pool_name={} sandbox_id={} run={} stage={} result={} " +
                    "reason={} duration_ms={}"
            when (outcome.result) {
                WarmupResult.SUCCESS, WarmupResult.CANCELLED -> {
                    if (logger.isDebugEnabled) {
                        logger.debug(
                            message,
                            config.poolName,
                            outcome.sandboxId,
                            run.generation,
                            outcome.stage.value,
                            outcome.result.value,
                            reason,
                            durationMs,
                        )
                    }
                }
                WarmupResult.FAILURE, WarmupResult.DROPPED -> {
                    if (!shouldLogTerminalWarning(outcome.reason)) return
                    val failure = outcome.error
                    logger.warn(
                        "$message error_category={} error_type={} error={}",
                        config.poolName,
                        outcome.sandboxId,
                        run.generation,
                        outcome.stage.value,
                        outcome.result.value,
                        reason,
                        durationMs,
                        outcome.errorCategory?.value ?: "none",
                        failure?.javaClass?.name,
                        failure?.message,
                        failure,
                    )
                }
            }
        }

        private fun failureReason(stage: WarmupStage): WarmupReason =
            when (stage) {
                WarmupStage.ADMISSION -> WarmupReason.UNEXPECTED_FAILURE
                WarmupStage.CREATE -> WarmupReason.CREATE_FAILED
                WarmupStage.READINESS -> WarmupReason.READINESS_TIMEOUT
                WarmupStage.PREPARE -> WarmupReason.PREPARE_FAILED
                WarmupStage.POST_PREPARE_READINESS -> WarmupReason.POST_PREPARE_READINESS_TIMEOUT
                WarmupStage.RENEW -> WarmupReason.RENEW_FAILED
                WarmupStage.COMMIT -> WarmupReason.COMMIT_FAILED
            }

        private fun shouldLogTerminalWarning(reason: WarmupReason?): Boolean {
            val index = (reason ?: WarmupReason.UNEXPECTED_FAILURE).ordinal
            val now = System.nanoTime()
            while (true) {
                val previous = run.lastTerminalWarnNanos.get(index)
                if (previous != 0L && now - previous < TERMINAL_WARN_INTERVAL_NANOS) return false
                if (run.lastTerminalWarnNanos.compareAndSet(index, previous, now)) return true
            }
        }

        private fun cleanupSandbox(failure: Throwable?) {
            val current = sandbox ?: return
            if (!localResourcesClosed) {
                val cleanupCause = failure ?: IllegalStateException("Warmup cancelled")
                killWarmupSandboxAfterFailure(current, cleanupCause)
                try {
                    current.close()
                } catch (closeFailure: Throwable) {
                    if (failure != null && closeFailure !== failure) failure.addSuppressed(closeFailure)
                }
                localResourcesClosed = true
            }
        }

        private fun closeCancelledSandboxLocally(): String? {
            val current = sandbox ?: return null
            if (localResourcesClosed) return null
            val sandboxId = current.id
            try {
                current.close()
            } catch (closeFailure: Throwable) {
                logger.warn(
                    "Pool cancelled warmup local cleanup failed: pool_name={} sandbox_id={} error={}",
                    config.poolName,
                    sandboxId,
                    closeFailure.message,
                )
            } finally {
                localResourcesClosed = true
                sandbox = null
            }
            return sandboxId
        }

        private fun finish() {
            removeStageCount()
            run.delayQueue.remove(this)
            run.activeWarmups.remove(this)
            run.warmingCount.decrementAndGet()
            endOperation(run)
        }

        private fun requireSandbox(): Sandbox = checkNotNull(sandbox) { "Warmup sandbox is not available" }

        @Synchronized
        private fun transitionTo(next: WarmupStage) {
            if (!stageCounted || completed.get() || stage == next) return
            run.stageCounts.decrementAndGet(stage.ordinal)
            stage = next
            run.stageCounts.incrementAndGet(next.ordinal)
        }

        @Synchronized
        private fun removeStageCount() {
            if (!stageCounted) return
            stageCounted = false
            run.stageCounts.decrementAndGet(stage.ordinal)
        }

        private fun canAdvance(): Boolean {
            val state = lifecycleState.get()
            return isCurrentRun(run) &&
                run.primaryOwned.get() &&
                run.leaderEpoch.get() == leaderEpoch &&
                (state == LifecycleState.RUNNING || state == LifecycleState.DRAINING)
        }

        private fun currentCancellationReason(): WarmupReason {
            val state = lifecycleState.get()
            if (run.leaderEpoch.get() != leaderEpoch) {
                return WarmupReason.PRIMARY_LOCK_LOST
            }
            if (!run.active.get() || currentRun !== run) return WarmupReason.RUN_RETIRED
            if (state == LifecycleState.STOPPED || state == LifecycleState.NOT_STARTED) {
                return WarmupReason.POOL_STOPPED
            }
            if (!run.primaryOwned.get()) return WarmupReason.PRIMARY_LOCK_LOST
            return WarmupReason.STALE_RUN
        }

        private fun <T> withTrace(block: () -> T): T {
            val currentTrace = trace
            return if (currentTrace == null) block() else currentTrace.withCurrent(block)
        }

        override fun getDelay(unit: TimeUnit): Long = unit.convert(dueNanos - System.nanoTime(), TimeUnit.NANOSECONDS)

        override fun compareTo(other: Delayed): Int {
            if (other === this) return 0
            return dueNanos.compareTo((other as TrackedWarmupTask).dueNanos)
        }
    }

    private fun dispatchWarmups(run: RunContext) {
        while (isCurrentRun(run)) {
            var permitHeld = false
            var dueTask: TrackedWarmupTask? = null
            try {
                run.warmupPermits.acquire()
                permitHeld = true
                val task = run.delayQueue.take()
                dueTask = task
                if (!isCurrentRun(run)) {
                    task.completeCancelled(WarmupReason.POOL_STOPPED)
                    continue
                }
                run.warmupExecutor.execute {
                    try {
                        task.processDue()
                    } finally {
                        run.warmupPermits.release()
                    }
                }
                permitHeld = false
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
                return
            } catch (_: RejectedExecutionException) {
                if (!isCurrentRun(run)) {
                    dueTask?.completeCancelled(WarmupReason.POOL_STOPPED)
                    return
                }
                run.dispatchRejectionCount.increment()
                dueTask?.rescheduleAfterRejection()
            } finally {
                if (permitHeld) run.warmupPermits.release()
            }
        }
    }

    private fun commitWarmupSandbox(
        run: RunContext,
        leaderEpoch: Long,
        sandboxId: String,
    ): WarmupCommitFailure? {
        run.runFence.readLock().lock()
        try {
            if (!canCommitWarmup(run, leaderEpoch)) {
                return WarmupCommitFailure(WarmupReason.STALE_RUN)
            }
            try {
                ensurePoolNamespaceActive()
                if (!stateStore.renewPrimaryLock(config.poolName, config.ownerId, config.primaryLockTtl)) {
                    markPrimaryLost(run)
                    logger.warn(
                        "Pool lost primary lock before putIdle; dropping warmup sandbox: " +
                            "pool_name={} sandbox_id={} run={}",
                        config.poolName,
                        sandboxId,
                        run.generation,
                    )
                    return WarmupCommitFailure(WarmupReason.PRIMARY_LOCK_LOST)
                }
                // Primary ownership may change concurrently with the remote renewal (for example,
                // when the heartbeat observes a lost lease). Re-check the local run fence before
                // publishing the sandbox to idle.
                if (!canCommitWarmup(run, leaderEpoch)) {
                    return WarmupCommitFailure(WarmupReason.STALE_RUN)
                }
                stateStore.putIdle(config.poolName, sandboxId)
                reconcileState.recordSuccess()
                logger.debug(
                    "Pool warmup sandbox entered idle: pool_name={} sandbox_id={} run={}",
                    config.poolName,
                    sandboxId,
                    run.generation,
                )
                return null
            } catch (failure: Exception) {
                if (isCurrentRun(run) && lifecycleState.get() == LifecycleState.RUNNING) {
                    reconcileState.recordAsyncFailure(failure.message)
                }
                try {
                    stateStore.removeIdle(config.poolName, sandboxId)
                } catch (_: Exception) {
                    // best-effort remove before remote cleanup
                }
                logger.warn(
                    "Pool warmup commit failed; dropped sandbox: pool_name={} sandbox_id={} run={} error={}",
                    config.poolName,
                    sandboxId,
                    run.generation,
                    failure.message,
                )
                return WarmupCommitFailure(WarmupReason.COMMIT_FAILED, failure)
            }
        } finally {
            run.runFence.readLock().unlock()
        }
    }

    private fun canCommitWarmup(
        run: RunContext,
        leaderEpoch: Long,
    ): Boolean {
        val state = lifecycleState.get()
        return isCurrentRun(run) &&
            run.primaryOwned.get() &&
            run.leaderEpoch.get() == leaderEpoch &&
            (state == LifecycleState.RUNNING || state == LifecycleState.DRAINING)
    }

    private fun saturatedAdd(
        base: Long,
        delta: Long,
    ): Long =
        if (delta > 0 && base > Long.MAX_VALUE - delta) {
            Long.MAX_VALUE
        } else {
            base + delta
        }

    private data class WarmupCommitFailure(
        val reason: WarmupReason,
        val error: Throwable? = null,
    )

    private fun cleanupSource(reason: WarmupReason): String =
        when (reason) {
            WarmupReason.CREATE_EXECUTOR_REJECTED -> "warmup-create-dropped"
            WarmupReason.PRIMARY_LOCK_LOST -> "warmup-lock-lost"
            else -> "warmup-${reason.value.replace('_', '-')}"
        }

    private enum class HealthStage {
        READINESS,
        POST_PREPARE,
    }

    private fun killWarmupSandboxAfterFailure(
        sandbox: Sandbox,
        failure: Throwable,
    ) {
        // A warmup preparer may restore the thread's interrupted status before propagating an
        // InterruptedException. OkHttp treats that status as cancellation and can reject the
        // cleanup request before the DELETE is sent. Temporarily clear it for the synchronous
        // cleanup, then restore it so executor shutdown semantics are preserved.
        val restoreInterrupt = Thread.interrupted() || failure.isCausedByInterruption()
        try {
            notifier.kill(config.poolName, sandbox, PooledSandboxDestroyReason.WARMUP_ROLLBACK)
        } catch (cleanupFailure: Throwable) {
            logger.warn(
                "Pool warmup sandbox preparer cleanup failed: pool_name={} sandbox_id={} error={}",
                config.poolName,
                sandbox.id,
                cleanupFailure.message,
            )
            if (cleanupFailure !== failure) {
                failure.addSuppressed(cleanupFailure)
            }
        } finally {
            if (restoreInterrupt) {
                Thread.currentThread().interrupt()
            }
        }
    }

    private fun buildWarmupSandbox(): Sandbox {
        sandboxCreator?.let {
            return buildSandboxFromCreator(
                creator = it,
                idleTimeout = config.idleTimeout,
                reason = PooledSandboxCreateContext.Reason.WARMUP,
                readyTimeout = config.warmupReadyTimeout,
                healthCheckPollingInterval = config.warmupHealthCheckPollingInterval,
                skipHealthCheck = true,
                customHealthCheck = config.warmupHealthCheck,
            )
        }

        val builder =
            creationSpec.applyToBuilder(
                Sandbox.builder()
                    .timeout(config.idleTimeout)
                    .readyTimeout(config.warmupReadyTimeout)
                    .healthCheckPollingInterval(config.warmupHealthCheckPollingInterval)
                    .skipHealthCheck(true)
                    .connectionConfig(warmupConnectionConfig)
                    .initializationConnectionConfig(warmupConnectionConfig.copyForSingleAttempt()),
            )
        config.warmupHealthCheck?.let { builder.healthCheck(it) }
        builder.onCreateRollback = {
                id,
                failure,
            ->
            notifier.afterKill(config.poolName, id, PooledSandboxDestroyReason.WARMUP_ROLLBACK, failure)
        }
        return builder.build()
    }

    private fun directCreate(
        sandboxTimeout: Duration?,
        policy: AcquirePolicy = AcquirePolicy.DIRECT_CREATE,
    ): Sandbox {
        // policy-aware namespace check: if the state store is down and the policy is a
        // fallthrough one, treat destroy-state as unknown and proceed to direct-create
        // instead of surfacing the outage. See ensurePoolNamespaceActiveForAcquire for
        // the full rationale.
        ensurePoolNamespaceActiveForAcquire(policy)
        sandboxCreator?.let {
            val sandbox =
                buildSandboxFromCreator(
                    creator = it,
                    idleTimeout = config.idleTimeout,
                    reason = PooledSandboxCreateContext.Reason.DIRECT_CREATE,
                    readyTimeout = config.acquireReadyTimeout,
                    healthCheckPollingInterval = config.acquireHealthCheckPollingInterval,
                    skipHealthCheck = config.acquireSkipHealthCheck,
                    customHealthCheck = config.acquireHealthCheck,
                )
            sandboxTimeout?.let { timeout ->
                try {
                    sandbox.renew(timeout)
                } catch (failure: Throwable) {
                    disposeSandboxAfterAcquireFailure(sandbox, failure)
                    throw failure
                }
            }
            ensurePoolNamespaceActiveOrDispose(sandbox, policy)
            return sandbox
        }

        val builder =
            creationSpec.applyToBuilder(
                Sandbox.builder()
                    .timeout(config.idleTimeout)
                    .readyTimeout(config.acquireReadyTimeout)
                    .healthCheckPollingInterval(config.acquireHealthCheckPollingInterval)
                    .skipHealthCheck(config.acquireSkipHealthCheck)
                    .connectionConfig(poolConnectionConfig),
            )
        config.acquireHealthCheck?.let { builder.healthCheck(it) }
        builder.onCreateRollback = {
                id,
                failure,
            ->
            notifier.afterKill(config.poolName, id, PooledSandboxDestroyReason.ACQUIRE_ROLLBACK, failure)
        }
        val sandbox = builder.build()
        // Renew is a candidate-specific step; failure means kill+close and rethrow.
        try {
            sandboxTimeout?.let { sandbox.renew(it) }
        } catch (failure: Throwable) {
            disposeSandboxAfterAcquireFailure(sandbox, failure)
            throw failure
        }
        // Post-create fence check uses the policy-aware helper so full state-store
        // outages degrade correctly under fallthrough policies; on rethrow the helper
        // has already killed and closed the sandbox.
        ensurePoolNamespaceActiveOrDispose(sandbox, policy)
        return sandbox
    }

    private fun ensurePoolNamespaceActive() {
        val state = stateStore.getDestroyState(config.poolName)
        if (state != PoolDestroyState.ACTIVE) {
            throw PoolDestroyedException("Pool namespace is $state: poolName=${config.poolName}")
        }
    }

    /**
     * Namespace-active check on the acquire path with graceful degradation.
     *
     * Same as [ensurePoolNamespaceActive], but when the state store itself is unavailable
     * ([PoolStateStoreUnavailableException]) and the effective [policy] falls through to
     * direct-create on empty idle, we treat the destroy state as *unknown* and allow the
     * acquire to proceed. This is the necessary counterpart to the state-store-outage
     * fallthrough already implemented at the `tryTakeIdle` and `directCreate` call sites
     * (see OSEP-0005 error-code matrix): without it a full Redis outage would short-circuit
     * acquire before the fallthrough branch could run, making `RETRY_NEXT_IDLE_THEN_CREATE`
     * and `DIRECT_CREATE` less available than documented.
     *
     * Fail-closed behavior for non-fallthrough policies ([AcquirePolicy.FAIL_FAST] /
     * [AcquirePolicy.RETRY_NEXT_IDLE]) is preserved: the outage is surfaced as-is so
     * callers can react.
     */
    private fun ensurePoolNamespaceActiveForAcquire(policy: AcquirePolicy) {
        try {
            ensurePoolNamespaceActive()
        } catch (e: PoolStateStoreUnavailableException) {
            if (!policyFallsThroughToDirectCreate(policy)) {
                throw e
            }
            logger.warn(
                "Acquire: state store unavailable during namespace check, " +
                    "assuming ACTIVE and degrading to direct-create per policy={} error={}",
                policy,
                e.message,
            )
        }
    }

    private fun throwIfPoolNamespaceDestroyed() {
        try {
            ensurePoolNamespaceActive()
        } catch (e: PoolDestroyedException) {
            throw e
        } catch (_: Exception) {
            return
        }
    }

    private fun isPoolNamespaceActive(): Boolean = stateStore.getDestroyState(config.poolName) == PoolDestroyState.ACTIVE

    /**
     * Post-create fence check.
     *
     * If [policy] is a fallthrough policy and the state store itself is unavailable
     * ([PoolStateStoreUnavailableException]), we cannot tell whether the pool was
     * destroyed, so we assume ACTIVE and keep the freshly-created sandbox (mirrors
     * the OSEP-0005 acquire-outage semantics). Non-fallthrough policies (and callers
     * that pass `policy=null`) keep the original fail-closed behavior for backward
     * compatibility.
     */
    private fun ensurePoolNamespaceActiveOrDispose(
        sandbox: Sandbox,
        policy: AcquirePolicy? = null,
    ) {
        try {
            ensurePoolNamespaceActive()
        } catch (e: PoolStateStoreUnavailableException) {
            if (policy != null && policyFallsThroughToDirectCreate(policy)) {
                logger.warn(
                    "Acquire: state store unavailable during post-create fence check, " +
                        "keeping sandbox and degrading per policy={} sandbox_id={} error={}",
                    policy,
                    sandbox.id,
                    e.message,
                )
                return
            }
            disposeSandboxAfterAcquireFailure(sandbox, e)
            throw e
        } catch (failure: Throwable) {
            disposeSandboxAfterAcquireFailure(sandbox, failure)
            throw failure
        }
    }

    private fun buildSandboxFromCreator(
        creator: PooledSandboxCreator,
        idleTimeout: Duration,
        reason: PooledSandboxCreateContext.Reason,
        readyTimeout: Duration,
        healthCheckPollingInterval: Duration,
        skipHealthCheck: Boolean,
        customHealthCheck: ((Sandbox) -> Boolean)?,
    ): Sandbox {
        val operationConnectionConfig =
            if (reason == PooledSandboxCreateContext.Reason.WARMUP) {
                warmupConnectionConfig
            } else {
                poolConnectionConfig
            }
        val context =
            PooledSandboxCreateContext(
                poolName = config.poolName,
                ownerId = config.ownerId,
                idleTimeout = idleTimeout,
                reason = reason,
                readyTimeout = readyTimeout,
                healthCheckPollingInterval = healthCheckPollingInterval,
                skipHealthCheck = skipHealthCheck,
                healthCheck = customHealthCheck,
                connectionConfig = operationConnectionConfig,
                createConnectionConfig =
                    if (reason == PooledSandboxCreateContext.Reason.WARMUP) {
                        operationConnectionConfig.copyForSingleAttempt()
                    } else {
                        operationConnectionConfig
                    },
            )
        return creator.create(context)
    }

    private fun beginOperation(run: RunContext) {
        run.inFlightOperations.incrementAndGet()
    }

    private fun endOperation(run: RunContext) {
        val remaining = run.inFlightOperations.decrementAndGet()
        if (remaining < 0) {
            run.inFlightOperations.set(0)
            logger.warn(
                "Pool in-flight counter underflow corrected: pool_name={} run={}",
                config.poolName,
                run.generation,
            )
            run.inFlightLock.lock()
            try {
                run.inFlightZero.signalAll()
            } finally {
                run.inFlightLock.unlock()
            }
            return
        }
        if (remaining == 0) {
            run.inFlightLock.lock()
            try {
                run.inFlightZero.signalAll()
            } finally {
                run.inFlightLock.unlock()
            }
        }
    }

    @Throws(InterruptedException::class)
    private fun awaitInFlightDrain(
        run: RunContext?,
        timeout: Duration,
    ): Boolean {
        if (run == null) return true
        val timeoutNanos = timeout.toNanos()
        if (timeoutNanos <= 0) {
            return run.inFlightOperations.get() == 0
        }
        val deadline = System.nanoTime() + timeoutNanos
        run.inFlightLock.lock()
        try {
            while (run.inFlightOperations.get() > 0) {
                val remaining = deadline - System.nanoTime()
                if (remaining <= 0) {
                    return false
                }
                run.inFlightZero.awaitNanos(remaining)
            }
            return true
        } finally {
            run.inFlightLock.unlock()
        }
    }

    private fun stopReconcile() {
        val run = currentRun
        run?.warmupSubmissionsOpen?.set(false)
        retireRun(run)
        reconcileTask?.cancel(true)
        reconcileTask = null
        primaryHeartbeatTask?.cancel(true)
        primaryHeartbeatTask = null
        warmupDispatcher?.let { forceShutdownExecutor(it, "warmup-dispatcher") }
        warmupDispatcher = null
        createExecutor?.let { shutdownExecutor(it, "create") }
        createExecutor = null
        warmupExecutor?.let { shutdownExecutor(it, "warmup") }
        warmupExecutor = null
        scheduler?.let { shutdownExecutor(it, "scheduler") }
        scheduler = null
        releasePrimaryLockBestEffort(run)
    }

    private fun beginGracefulReconcileStop() {
        reconcileTask?.cancel(false)
        reconcileTask = null
    }

    private fun completeGracefulReconcileStop() {
        val run = currentRun
        retireRun(run)
        warmupDispatcher?.let { forceShutdownExecutor(it, "warmup-dispatcher") }
        warmupDispatcher = null
        createExecutor?.let { shutdownExecutor(it, "create") }
        createExecutor = null
        warmupExecutor?.let { shutdownExecutor(it, "warmup") }
        warmupExecutor = null
        primaryHeartbeatTask?.cancel(false)
        primaryHeartbeatTask = null
        scheduler?.let { shutdownExecutor(it, "scheduler") }
        scheduler = null
        releasePrimaryLockBestEffort(run)
    }

    private fun forceStopReconcileAfterGracefulDrain() {
        val run = currentRun
        retireRun(run)
        warmupDispatcher?.let { forceShutdownExecutor(it, "warmup-dispatcher") }
        warmupDispatcher = null
        createExecutor?.let { forceShutdownExecutor(it, "create") }
        createExecutor = null
        warmupExecutor?.let { forceShutdownExecutor(it, "warmup") }
        warmupExecutor = null
        primaryHeartbeatTask?.cancel(true)
        primaryHeartbeatTask = null
        scheduler?.let { shutdownExecutor(it, "scheduler") }
        scheduler = null
        releasePrimaryLockBestEffort(run)
    }

    private fun stopAfterNamespaceDestroyed() {
        if (lifecycleState.get() != LifecycleState.RUNNING) return
        val run: RunContext?
        val disp: ExecutorService?
        val createExec: ExecutorService?
        val warmupExec: ExecutorService?
        val sched: ScheduledExecutorService?
        synchronized(this) {
            if (!lifecycleState.compareAndSet(LifecycleState.RUNNING, LifecycleState.STOPPED)) return
            run = currentRun
            run?.warmupSubmissionsOpen?.set(false)
            retireRun(run)
            reconcileTask?.cancel(false)
            reconcileTask = null
            primaryHeartbeatTask?.cancel(false)
            primaryHeartbeatTask = null
            disp = warmupDispatcher
            warmupDispatcher = null
            createExec = createExecutor
            createExecutor = null
            warmupExec = warmupExecutor
            warmupExecutor = null
            sched = scheduler
            scheduler = null
        }
        disp?.shutdownNow()
        createExec?.let { completeDroppedTasks(it.shutdownNow()) }
        warmupExec?.let { completeDroppedTasks(it.shutdownNow()) }
        sched?.shutdown()
        releasePrimaryLockBestEffort(run)
        closeProvider()
    }

    private fun releasePrimaryLockBestEffort(run: RunContext? = currentRun) {
        try {
            stateStore.releasePrimaryLock(config.poolName, config.ownerId)
        } catch (e: Exception) {
            logger.warn(
                "Pool primary lock release failed (best-effort): pool_name={} owner_id={} error={}",
                config.poolName,
                config.ownerId,
                e.message,
            )
        } finally {
            run?.primaryOwned?.set(false)
        }
    }

    private fun shutdownExecutor(
        executor: ExecutorService,
        role: String,
    ) {
        executor.shutdown()
        try {
            if (executor.awaitTermination(5, TimeUnit.SECONDS)) return
            val dropped = executor.shutdownNow()
            completeDroppedTasks(dropped)
            if (!executor.awaitTermination(5, TimeUnit.SECONDS)) {
                logger.warn(
                    "Pool {} executor did not terminate after forced stop: pool_name={} dropped_tasks={}",
                    role,
                    config.poolName,
                    dropped.size,
                )
            }
        } catch (_: InterruptedException) {
            val dropped = executor.shutdownNow()
            completeDroppedTasks(dropped)
            Thread.currentThread().interrupt()
            logger.warn(
                "Pool {} executor shutdown interrupted; forced stop issued: pool_name={} dropped_tasks={}",
                role,
                config.poolName,
                dropped.size,
            )
        }
    }

    private fun forceShutdownExecutor(
        executor: ExecutorService,
        role: String,
    ) {
        val dropped = executor.shutdownNow()
        completeDroppedTasks(dropped)
        try {
            if (!executor.awaitTermination(5, TimeUnit.SECONDS)) {
                logger.warn(
                    "Pool {} executor did not terminate after forced stop: pool_name={} dropped_tasks={}",
                    role,
                    config.poolName,
                    dropped.size,
                )
            }
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
            logger.warn(
                "Pool {} executor forced stop wait interrupted: pool_name={} dropped_tasks={}",
                role,
                config.poolName,
                dropped.size,
            )
        }
    }

    private fun closeProvider() {
        try {
            sandboxManager?.close()
        } catch (e: Exception) {
            logger.warn("Error closing pool SandboxManager", e)
        }
        sandboxManager = null
        // Evict the pool-created shared pool so its idle connections are
        // released on shutdown. A user-provided pool is never touched here.
        try {
            sharedConnectionPool?.evictAll()
        } catch (e: Exception) {
            logger.warn("Error evicting pool shared connection pool", e)
        }
    }

    private fun isCurrentRun(run: RunContext): Boolean = currentRun === run && run.active.get()

    private fun retireRun(run: RunContext?) {
        if (run == null) return
        run.runFence.writeLock().lock()
        try {
            run.active.set(false)
            if (currentRun === run) {
                currentRun = null
            }
        } finally {
            run.runFence.writeLock().unlock()
        }
        cancelDelayedWarmups(run, WarmupReason.RUN_RETIRED)
    }

    /**
     * Internal identity and executors for one start/shutdown lifecycle.
     *
     * Warmup workers capture this context so a task that outlives forced shutdown can only
     * complete against the scheduler that submitted it. [runFence] linearizes retirement with
     * destructive idle takes and final warmup commits, while its shared read side allows those
     * normal operations to proceed concurrently. Fair ordering prevents continuous readers from
     * starving a queued retirement writer.
     */
    private class RunContext(
        val generation: Long,
        val scheduler: ScheduledExecutorService,
        val createExecutor: ExecutorService,
        val warmupExecutor: ExecutorService,
        val cancellationCleanupExecutor: ExecutorService,
        warmupConcurrency: Int,
    ) {
        val active = AtomicBoolean(true)
        val runFence = ReentrantReadWriteLock(true)
        val warmingCount = AtomicInteger(0)
        val warmupSubmissionsOpen = AtomicBoolean(true)
        val primaryOwned = AtomicBoolean(false)
        val leaderEpoch = AtomicLong(0)
        val delayQueue = DelayQueue<TrackedWarmupTask>()
        val warmupPermits = Semaphore(warmupConcurrency)
        val activeWarmups = ConcurrentHashMap.newKeySet<TrackedWarmupTask>()
        val inFlightOperations = AtomicInteger(0)
        val inFlightLock = ReentrantLock()
        val inFlightZero: Condition = inFlightLock.newCondition()
        val stageCounts = AtomicIntegerArray(WarmupStage.entries.size)
        val admissionCount = LongAdder()
        val terminalCounts = Array(WarmupResult.entries.size) { LongAdder() }
        val reasonCounts = Array(WarmupReason.entries.size) { LongAdder() }
        val dispatchRejectionCount = LongAdder()
        val healthStageCompletionCount = LongAdder()
        val healthFalseCount = LongAdder()
        val healthExceptionCount = LongAdder()
        val healthSchedulerDelayNanos = LongAdder()
        val lastAdmissionCount = AtomicLong(0L)
        val lastTerminalCounts = AtomicLongArray(WarmupResult.entries.size)
        val lastReasonCounts = AtomicLongArray(WarmupReason.entries.size)
        val lastDispatchRejectionCount = AtomicLong(0L)
        val lastHealthStageCompletionCount = AtomicLong(0L)
        val lastHealthFalseCount = AtomicLong(0L)
        val lastHealthExceptionCount = AtomicLong(0L)
        val lastHealthSchedulerDelayNanos = AtomicLong(0L)
        val lastTerminalWarnNanos = AtomicLongArray(WarmupReason.entries.size)
        val nextSummaryNanos = AtomicLong(System.nanoTime() + POOL_SUMMARY_INTERVAL_NANOS)
    }

    @Suppress("ktlint:standard:property-naming")
    private enum class LifecycleState {
        NOT_STARTED,
        STARTING,
        RUNNING,
        DRAINING,
        STOPPED,
        ;

        fun toPublicState(): PoolLifecycleState =
            when (this) {
                NOT_STARTED -> PoolLifecycleState.NOT_STARTED
                STARTING -> PoolLifecycleState.STARTING
                RUNNING -> PoolLifecycleState.RUNNING
                DRAINING -> PoolLifecycleState.DRAINING
                STOPPED -> PoolLifecycleState.STOPPED
            }
    }

    companion object {
        private const val RECONCILE_INTERVAL_MS = 1_000L
        private val POOL_SUMMARY_INTERVAL_NANOS = TimeUnit.SECONDS.toNanos(30L)
        private val TERMINAL_WARN_INTERVAL_NANOS = TimeUnit.SECONDS.toNanos(30L)
        private const val CREATE_EXECUTOR_HEADROOM = 1.5
        private const val EXECUTOR_KEEP_ALIVE_SECONDS = 30L
        private const val CANCELLATION_CLEANUP_CONCURRENCY = 4
        private const val CANCELLATION_CLEANUP_QUEUE_CAPACITY = 256
        private val DISPATCH_REJECTION_RETRY_NANOS = TimeUnit.MILLISECONDS.toNanos(10)

        /** Keep-alive of the pool-created shared connection pool. */
        private const val DEFAULT_SHARED_POOL_KEEPALIVE_MINUTES = 5L

        @JvmStatic
        fun builder(): Builder = Builder()

        private fun defaultIdleSandboxConnector(
            config: PoolConfig,
            connectionConfig: ConnectionConfig,
        ): (String) -> Sandbox =
            { sandboxId ->
                Sandbox.connector()
                    .sandboxId(sandboxId)
                    .connectTimeout(config.acquireReadyTimeout)
                    .healthCheckPollingInterval(config.acquireHealthCheckPollingInterval)
                    .skipHealthCheck(config.acquireSkipHealthCheck)
                    .connectionConfig(connectionConfig)
                    .run {
                        config.acquireHealthCheck?.let { healthCheck(it) } ?: this
                    }.connect()
            }
    }

    class Builder internal constructor() {
        private var config: PoolConfig? = null

        fun config(config: PoolConfig): Builder {
            this.config = config
            return this
        }

        fun poolName(poolName: String): Builder {
            configBuilder.poolName(poolName)
            return this
        }

        fun ownerId(ownerId: String): Builder {
            configBuilder.ownerId(ownerId)
            return this
        }

        fun maxIdle(maxIdle: Int): Builder {
            configBuilder.maxIdle(maxIdle)
            return this
        }

        fun warmupCreateQps(warmupCreateQps: Int): Builder {
            configBuilder.warmupCreateQps(warmupCreateQps)
            return this
        }

        fun stateStore(stateStore: PoolStateStore): Builder {
            configBuilder.stateStore(stateStore)
            return this
        }

        fun connectionConfig(connectionConfig: ConnectionConfig): Builder {
            configBuilder.connectionConfig(connectionConfig)
            return this
        }

        fun creationSpec(creationSpec: PoolCreationSpec): Builder {
            configBuilder.creationSpec(creationSpec)
            return this
        }

        fun sandboxDestroyer(sandboxDestroyer: PooledSandboxDestroyer): Builder {
            configBuilder.sandboxDestroyer(sandboxDestroyer)
            return this
        }

        fun sandboxCreator(sandboxCreator: PooledSandboxCreator): Builder {
            configBuilder.sandboxCreator(sandboxCreator)
            return this
        }

        fun warmupConcurrency(warmupConcurrency: Int): Builder {
            configBuilder.warmupConcurrency(warmupConcurrency)
            return this
        }

        fun primaryLockTtl(primaryLockTtl: Duration): Builder {
            configBuilder.primaryLockTtl(primaryLockTtl)
            return this
        }

        fun degradedThreshold(degradedThreshold: Int): Builder {
            configBuilder.degradedThreshold(degradedThreshold)
            return this
        }

        fun acquireReadyTimeout(acquireReadyTimeout: Duration): Builder {
            configBuilder.acquireReadyTimeout(acquireReadyTimeout)
            return this
        }

        fun acquireHealthCheckPollingInterval(acquireHealthCheckPollingInterval: Duration): Builder {
            configBuilder.acquireHealthCheckPollingInterval(acquireHealthCheckPollingInterval)
            return this
        }

        fun acquireHealthCheck(acquireHealthCheck: (Sandbox) -> Boolean): Builder {
            configBuilder.acquireHealthCheck(acquireHealthCheck)
            return this
        }

        @JvmOverloads
        fun acquireSkipHealthCheck(acquireSkipHealthCheck: Boolean = true): Builder {
            configBuilder.acquireSkipHealthCheck(acquireSkipHealthCheck)
            return this
        }

        fun acquireMinRemainingTtl(acquireMinRemainingTtl: Duration): Builder {
            configBuilder.acquireMinRemainingTtl(acquireMinRemainingTtl)
            return this
        }

        fun warmupReadyTimeout(warmupReadyTimeout: Duration): Builder {
            configBuilder.warmupReadyTimeout(warmupReadyTimeout)
            return this
        }

        fun warmupHealthCheckInitialDelay(warmupHealthCheckInitialDelay: Duration): Builder {
            configBuilder.warmupHealthCheckInitialDelay(warmupHealthCheckInitialDelay)
            return this
        }

        fun warmupHealthCheckPollingInterval(warmupHealthCheckPollingInterval: Duration): Builder {
            configBuilder.warmupHealthCheckPollingInterval(warmupHealthCheckPollingInterval)
            return this
        }

        fun warmupHealthCheck(warmupHealthCheck: (Sandbox) -> Boolean): Builder {
            configBuilder.warmupHealthCheck(warmupHealthCheck)
            return this
        }

        fun warmupSandboxPreparer(warmupSandboxPreparer: SandboxPreparer): Builder {
            configBuilder.warmupSandboxPreparer(warmupSandboxPreparer)
            return this
        }

        fun warmupPostPrepareHealthCheck(warmupPostPrepareHealthCheck: (Sandbox) -> Boolean): Builder {
            configBuilder.warmupPostPrepareHealthCheck(warmupPostPrepareHealthCheck)
            return this
        }

        fun warmupPostPrepareHealthCheckTimeout(warmupPostPrepareHealthCheckTimeout: Duration): Builder {
            configBuilder.warmupPostPrepareHealthCheckTimeout(warmupPostPrepareHealthCheckTimeout)
            return this
        }

        @JvmOverloads
        fun warmupSkipHealthCheck(warmupSkipHealthCheck: Boolean = true): Builder {
            configBuilder.warmupSkipHealthCheck(warmupSkipHealthCheck)
            return this
        }

        fun drainTimeout(drainTimeout: Duration): Builder {
            configBuilder.drainTimeout(drainTimeout)
            return this
        }

        fun idleTimeout(idleTimeout: Duration): Builder {
            configBuilder.idleTimeout(idleTimeout)
            return this
        }

        fun maxAcquireRetries(maxAcquireRetries: Int): Builder {
            configBuilder.maxAcquireRetries(maxAcquireRetries)
            return this
        }

        private val configBuilder = PoolConfig.builder()

        fun build(): SandboxPool {
            val cfg = config ?: configBuilder.build()
            return SandboxPool(cfg)
        }
    }
}

internal fun PoolCreationSpec.applyToBuilder(builder: Sandbox.Builder): Sandbox.Builder {
    val configuredBuilder =
        builder
            .imageSpec(imageSpec)
            .entrypoint(entrypoint)
            .resource(resource)
            .env(env)
            .metadata(metadata)
            .extensions(extensions)
            .volumes(volumes ?: emptyList())
            .secureAccess(secureAccess)

    networkPolicy?.let { configuredBuilder.networkPolicy(it) }
    credentialProxy?.let { configuredBuilder.credentialProxy(it) }
    platform?.let { configuredBuilder.platform(it) }
    return configuredBuilder
}
