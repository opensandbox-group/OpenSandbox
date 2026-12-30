// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

using OpenSandbox.Adapters;
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Factory;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Microsoft.Extensions.Logging;
using Microsoft.Extensions.Logging.Abstractions;
using System.Diagnostics;
using System.Text.RegularExpressions;

namespace OpenSandbox;

/// <summary>
/// Main entry point for interacting with a sandbox.
/// </summary>
/// <remarks>
/// <see cref="DisposeAsync"/> releases local SDK resources (HTTP clients and adapters) only.
/// To terminate the remote sandbox instance, call <see cref="KillAsync"/>.
/// </remarks>
public sealed class Sandbox : IAsyncDisposable
{
    private static readonly Regex HostPathPattern = new("^(/|[A-Za-z]:[\\\\/])", RegexOptions.Compiled);

    public string Id { get; }

    public ConnectionConfig ConnectionConfig { get; }

    public IExecdCommands Commands { get; }

    public ISandboxFiles Files { get; }

    /// <summary>
    /// Returns an independent filesystem client using explicit Linux credentials.
    /// Unsupported servers fail without falling back to the default identity.
    /// </summary>
    public ISandboxFiles FilesWithIdentity(uint uid, uint gid)
    {
        if (Files is not IIdentitySandboxFiles adapter)
            throw new NotSupportedException("The selected filesystem adapter does not support execution identity.");
        return adapter.WithIdentity(uid, gid);
    }

    public IExecdHealth Health { get; }

    public IExecdMetrics Metrics { get; }

    public IIsolatedSessions Isolation { get; }

    /// <summary>
    /// Gets the sandbox-scoped Credential Vault service.
    /// </summary>
    /// <remarks>
    /// Direct sidecar sandboxes write straight to the sandbox egress sidecar.
    /// Template-backed sandboxes route through the lifecycle control plane
    /// (OSEP-0022): the server relays vault revisions to the egress-held vault
    /// over the FastPath handler relay, so the ack is synchronous and values
    /// never appear on any read. A 412 patch failure means another writer won
    /// the revision — re-read and retry with the fresh <c>ExpectedRevision</c>.
    /// </remarks>
    /// <exception cref="SandboxException">
    /// Thrown for a template-backed sandbox whose adapter factory did not
    /// provide a Credential Vault service. For direct sidecar sandboxes the
    /// unavailable marker is returned instead and each operation throws
    /// <see cref="InvalidArgumentException"/> when invoked.
    /// </exception>
    public ICredentialVault CredentialVault
    {
        get
        {
            if (Origin == SandboxOrigin.Template && _credentialVault is UnavailableCredentialVault)
            {
                throw new SandboxException(
                    "Credential Vault is not available: the adapter factory did not provide a Credential Vault service. Provide NetworkPolicyStack.CredentialVault (the server-routed vault for template-backed sandboxes) or EgressStack.CredentialVault in the adapter factory.");
            }

            return _credentialVault;
        }
    }

    /// <summary>
    /// Gets the origin backing this sandbox (see <see cref="Models.SandboxOrigin"/>).
    /// </summary>
    /// <remarks>
    /// <see cref="Models.SandboxOrigin.Template"/> when the sandbox runs on a fsb
    /// golden-image template: set locally by <see cref="CreateFromTemplateAsync"/>,
    /// and reported by the server's OPEN-SANDBOX-ORIGIN response header otherwise
    /// (also honored for snapshot restores, which boot the template's published
    /// artifact set). <see cref="Models.SandboxOrigin.Unknown"/> for everything else.
    /// Template-backed sandboxes route egress policy operations through the
    /// lifecycle control plane (/sandboxes/{sandboxId}/networkpolicy) instead of
    /// the sandbox-side egress sidecar.
    /// </remarks>
    public string Origin { get; }

    private readonly ICredentialVault _credentialVault;
    private readonly IEgress _egress;

    private readonly ISandboxes _sandboxes;
    private readonly IDiagnostics? _diagnostics;

    private IDiagnostics Diagnostics => _diagnostics
        ?? throw new NotSupportedException("The adapter factory does not provide diagnostics.");
    private readonly IAdapterFactory _adapterFactory;
    private readonly string _lifecycleBaseUrl;
    private readonly string _execdBaseUrl;
    private readonly HttpClientProvider _httpClientProvider;
    private readonly ILoggerFactory _loggerFactory;
    private readonly ILogger _logger;
    private bool _disposed;

    internal HttpClientProvider SharedHttpClientProvider => _httpClientProvider;
    internal ILoggerFactory SharedLoggerFactory => _loggerFactory;

    private Sandbox(
        string id,
        ConnectionConfig connectionConfig,
        IAdapterFactory adapterFactory,
        string lifecycleBaseUrl,
        string execdBaseUrl,
        ILoggerFactory loggerFactory,
        HttpClientProvider httpClientProvider,
        ISandboxes sandboxes,
        IExecdCommands commands,
        ISandboxFiles files,
        IExecdHealth health,
        IExecdMetrics metrics,
        IIsolatedSessions isolated,
        IEgress egress,
        ICredentialVault? credentialVault,
        string? origin = null,
        IDiagnostics? diagnostics = null)
    {
        Id = id;
        ConnectionConfig = connectionConfig;
        _adapterFactory = adapterFactory;
        _lifecycleBaseUrl = lifecycleBaseUrl;
        _execdBaseUrl = execdBaseUrl;
        _loggerFactory = loggerFactory ?? NullLoggerFactory.Instance;
        _httpClientProvider = httpClientProvider;
        _logger = _loggerFactory.CreateLogger("OpenSandbox.Sandbox");
        _sandboxes = sandboxes;
        _diagnostics = diagnostics;
        Commands = commands;
        Files = files;
        Health = health;
        Metrics = metrics;
        Isolation = isolated;
        _egress = egress;
        Origin = origin ?? SandboxOrigin.Unknown;
        _credentialVault = credentialVault
            ?? egress as ICredentialVault
            ?? new UnavailableCredentialVault();
    }

    /// <summary>
    /// Creates a new sandbox.
    /// </summary>
    /// <returns>The created sandbox.</returns>
    /// <exception cref="InvalidArgumentException">Thrown when request options are invalid.</exception>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    /// <exception cref="SandboxReadyTimeoutException">Thrown when readiness checks exceed timeout.</exception>
    /// <exception cref="SandboxException">Thrown when sandbox creation fails.</exception>
    public static async Task<Sandbox> CreateAsync(
        SandboxCreateOptions options,
        CancellationToken cancellationToken = default)
    {
        var connectionConfig = options.ConnectionConfig ?? new ConnectionConfig();
        var hasImage = !string.IsNullOrWhiteSpace(options.Image);
        var hasSnapshotId = !string.IsNullOrWhiteSpace(options.SnapshotId);
        var hasPoolRef = options.Extensions != null
            && options.Extensions.TryGetValue("poolRef", out var poolRef)
            && !string.IsNullOrWhiteSpace(poolRef);
        string? snapshotId = options.SnapshotId;
        if (hasPoolRef)
        {
            if (hasSnapshotId)
            {
                throw new InvalidArgumentException("SnapshotId cannot be used together with extensions.poolRef.");
            }

            snapshotId = null;
        }
        else if (hasImage == hasSnapshotId)
        {
            throw new InvalidArgumentException(
                "Specify exactly one of Image or SnapshotId, or use extensions.poolRef for a pool allocation.");
        }
        if (options.InheritSnapshotResources && string.IsNullOrWhiteSpace(snapshotId))
        {
            throw new InvalidArgumentException("InheritSnapshotResources requires a snapshot ID.");
        }
        if (!string.IsNullOrWhiteSpace(snapshotId) && options.Entrypoint is not null)
        {
            throw new InvalidArgumentException("Entrypoint must be omitted when SnapshotId is provided.");
        }
        options.Lifecycle?.IdlePolicy?.Validate();
        options.Lifecycle?.RenewalPolicy?.Validate();
        ValidateHostPaths(options.Volumes);
        var hasWorkloadSource = hasImage || !string.IsNullOrWhiteSpace(snapshotId);
        var startupSource = hasImage ? options.Image : snapshotId;

        if (options.NetworkPolicy?.Egress is { Count: > 0 })
        {
            NetworkPolicyCodec.ValidateRules(options.NetworkPolicy.Egress, nameof(options.NetworkPolicy.Egress));
        }

        var request = new CreateSandboxRequest
        {
            Image = hasImage
                ? new ImageSpec
                {
                    Uri = options.Image!,
                    Auth = options.ImageAuth
                }
                : null,
            SnapshotId = snapshotId,
            Entrypoint = hasImage
                ? options.Entrypoint ?? Constants.DefaultEntrypoint
                : options.Entrypoint,
            Timeout = options.ManualCleanup ? null : options.TimeoutSeconds ?? Constants.DefaultTimeoutSeconds,
            ResourceLimits = options.Resource ?? (hasWorkloadSource && !options.InheritSnapshotResources ? Constants.DefaultResourceLimits : null),
            ResourceRequests = options.ResourceRequests,
            Env = options.Env,
            SecureAccess = options.SecureAccess,
            Metadata = options.Metadata,
            Lifecycle = options.Lifecycle,
            Platform = options.Platform,
            NetworkPolicy = options.NetworkPolicy != null
                ? new NetworkPolicy
                {
                    DefaultAction = options.NetworkPolicy.DefaultAction ?? NetworkRuleAction.Deny,
                    Egress = options.NetworkPolicy.Egress
                }
                : null,
            CredentialProxy = options.CredentialProxy,
            Volumes = options.Volumes,
            Extensions = options.Extensions?.ToDictionary(kv => kv.Key, kv => (object)kv.Value)
        };

        return await LaunchAsync(
            request,
            startupSource,
            SandboxOrigin.Unknown,
            connectionConfig,
            options.Diagnostics,
            options.AdapterFactory,
            options.SkipHealthCheck,
            options.HealthCheck,
            options.ReadyTimeoutSeconds,
            options.HealthCheckPollingInterval,
            cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Creates a new sandbox from a Succeeded fsb template.
    /// </summary>
    /// <remarks>
    /// Template mode fixes the workload shape on the server: the entrypoint,
    /// resources, volumes, platform and lifecycle hooks of the sandbox
    /// come from the template's golden image and cannot be overridden here.
    /// Metadata, network policy, extensions, env and the OSEP-0024 idle policy
    /// (control-plane state, not workload shape) may accompany the template
    /// id, and the timeout is required. Without env or
    /// <c>extensions["bootstrap.execd.runtime-init"] = "enable"</c>, template creates
    /// remain compatible with legacy pools. Passing env requires
    /// <c>extensions["bootstrap.execd.runtime-init"] = "enable"</c> on a
    /// runtime-init-capable pool; env applies only to new standard commands and
    /// bash/PTY sessions and does not restart the entrypoint. The created sandbox
    /// routes egress policy operations through the lifecycle control plane.
    /// </remarks>
    /// <returns>The created sandbox.</returns>
    /// <exception cref="InvalidArgumentException">Thrown when request options are invalid.</exception>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    /// <exception cref="SandboxReadyTimeoutException">Thrown when readiness checks exceed timeout.</exception>
    /// <exception cref="SandboxException">Thrown when sandbox creation fails.</exception>
    public static async Task<Sandbox> CreateFromTemplateAsync(
        SandboxCreateFromTemplateOptions options,
        CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(options.TemplateId))
        {
            throw new InvalidArgumentException("TemplateId must be specified.");
        }
        options.IdlePolicy?.Validate();

        var connectionConfig = options.ConnectionConfig ?? new ConnectionConfig();
        if (options.NetworkPolicy?.Egress is { Count: > 0 })
        {
            NetworkPolicyCodec.ValidateRules(options.NetworkPolicy.Egress, nameof(options.NetworkPolicy.Egress));
        }

        var request = new CreateSandboxRequest
        {
            TemplateId = options.TemplateId,
            Timeout = options.TimeoutSeconds,
            Env = options.Env,
            SecureAccess = options.SecureAccess,
            Metadata = options.Metadata,
            NetworkPolicy = options.NetworkPolicy != null
                ? new NetworkPolicy
                {
                    DefaultAction = options.NetworkPolicy.DefaultAction ?? NetworkRuleAction.Deny,
                    Egress = options.NetworkPolicy.Egress
                }
                : null,
            Extensions = options.Extensions?.ToDictionary(kv => kv.Key, kv => (object)kv.Value),
            Lifecycle = options.IdlePolicy != null
                ? new SandboxLifecycle { IdlePolicy = options.IdlePolicy }
                : null
        };

        return await LaunchAsync(
            request,
            $"template:{options.TemplateId}",
            SandboxOrigin.Template,
            connectionConfig,
            options.Diagnostics,
            options.AdapterFactory,
            options.SkipHealthCheck,
            options.HealthCheck,
            options.ReadyTimeoutSeconds,
            options.HealthCheckPollingInterval,
            cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Shared create flow: create the remote sandbox, resolve the execd endpoint,
    /// attach services (routing egress through the lifecycle control plane for
    /// template-backed sandboxes) and verify readiness.
    /// </summary>
    private static async Task<Sandbox> LaunchAsync(
        CreateSandboxRequest request,
        string? startupSource,
        string origin,
        ConnectionConfig connectionConfig,
        SdkDiagnosticsOptions? diagnostics,
        IAdapterFactory? adapterFactory,
        bool skipHealthCheck,
        Func<Sandbox, Task<bool>>? healthCheck,
        int? readyTimeoutSeconds,
        int? healthCheckPollingInterval,
        CancellationToken cancellationToken)
    {
        var loggerFactory = diagnostics?.LoggerFactory ?? NullLoggerFactory.Instance;
        var logger = loggerFactory.CreateLogger("OpenSandbox.Sandbox");
        var lifecycleBaseUrl = connectionConfig.GetBaseUrl();
        var factory = adapterFactory ?? DefaultAdapterFactory.Create();
        var createStopwatch = Stopwatch.StartNew();
        var httpClientProvider = new HttpClientProvider(connectionConfig, loggerFactory);

        ISandboxes sandboxes;
        IDiagnostics? diagnosticService;
        logger.LogInformation(
            "Creating sandbox (startupSource={StartupSource}, useServerProxy={UseServerProxy})",
            startupSource,
            connectionConfig.UseServerProxy);
        try
        {
            var lifecycleStack = factory.CreateLifecycleStack(new CreateLifecycleStackOptions
            {
                ConnectionConfig = connectionConfig,
                LifecycleBaseUrl = lifecycleBaseUrl,
                HttpClientProvider = httpClientProvider,
                LoggerFactory = loggerFactory
            });
            sandboxes = lifecycleStack.Sandboxes;
            diagnosticService = lifecycleStack.Diagnostics;
        }
        catch
        {
            logger.LogError("Failed to initialize lifecycle adapters while creating sandbox");
            LifecycleMetricsReporter.ReportSandboxCreate(
                connectionConfig,
                sandboxId: null,
                image: startupSource,
                createDurationMs: createStopwatch.ElapsedMilliseconds,
                success: false,
                loggerFactory);
            httpClientProvider.Dispose();
            throw;
        }

        string? sandboxId = null;
        try
        {
            var created = await sandboxes.CreateSandboxAsync(request, cancellationToken).ConfigureAwait(false);
            sandboxId = created.Id;
            logger.LogInformation("Sandbox created: {SandboxId}", sandboxId);

            // Resolve endpoints through a readiness budget like ConnectAsync
            // (fresh sandboxes may 404 with POD_IP_NOT_AVAILABLE).
            using var budget = new ReadinessBudget(
                readyTimeoutSeconds ?? Constants.DefaultReadyTimeoutSeconds,
                cancellationToken);
            var interval = healthCheckPollingInterval ?? Constants.DefaultHealthCheckPollingIntervalMillis;
            var protocol = connectionConfig.Protocol == ConnectionProtocol.Https ? "https" : "http";

            var endpoint = await budget.Endpoint(token => sandboxes.GetSandboxEndpointAsync(
                sandboxId,
                Constants.DefaultExecdPort,
                connectionConfig.UseServerProxy,
                token), interval).ConfigureAwait(false);
            var execdBaseUrl = $"{protocol}://{endpoint.EndpointAddress}";
            var execdHeaders = DefaultAdapterFactory.BuildDataPlaneHeaders(connectionConfig, endpoint.Headers);

            var execdStack = factory.CreateExecdStack(new CreateExecdStackOptions
            {
                ConnectionConfig = connectionConfig,
                ExecdBaseUrl = execdBaseUrl,
                ExecdHeaders = execdHeaders,
                HttpClientProvider = httpClientProvider,
                LoggerFactory = loggerFactory
            });

            // The server is authoritative about the runtime backing: for
            // fsb-prefixed sandboxes it reports `template` even when the create
            // used an image or snapshotId (a restore boots the template's
            // published artifact set). Such sandboxes have no sandbox-side
            // egress sidecar, so the sidecar endpoint is never resolved and the
            // egress service routes through the lifecycle control plane.
            var effectiveOrigin = endpoint.Origin ?? origin;
            IEgress egress;
            ICredentialVault? credentialVault = null;
            if (effectiveOrigin == SandboxOrigin.Template)
            {
                logger.LogInformation(
                    "Sandbox {SandboxId} is template-backed; routing egress policy through the lifecycle control plane",
                    sandboxId);
                var policyStack = factory.CreateNetworkPolicyStack(new CreateNetworkPolicyStackOptions
                {
                    ConnectionConfig = connectionConfig,
                    LifecycleBaseUrl = lifecycleBaseUrl,
                    SandboxId = sandboxId,
                    HttpClientProvider = httpClientProvider,
                    LoggerFactory = loggerFactory
                });
                egress = policyStack.Egress;
                credentialVault = policyStack.CredentialVault;
            }
            else
            {
                var egressEndpoint = await budget.Endpoint(token => sandboxes.GetSandboxEndpointAsync(
                    sandboxId,
                    Constants.DefaultEgressPort,
                    connectionConfig.UseServerProxy,
                    token), interval).ConfigureAwait(false);
                var egressBaseUrl = $"{protocol}://{egressEndpoint.EndpointAddress}";
                var egressHeaders = DefaultAdapterFactory.BuildDataPlaneHeaders(connectionConfig, egressEndpoint.Headers);

                var egressStack = factory.CreateEgressStack(new CreateEgressStackOptions
                {
                    ConnectionConfig = connectionConfig,
                    EgressBaseUrl = egressBaseUrl,
                    EgressHeaders = egressHeaders,
                    HttpClientProvider = httpClientProvider,
                    LoggerFactory = loggerFactory
                });
                egress = egressStack.Egress;
                credentialVault = egressStack.CredentialVault;
            }

            var sandbox = new Sandbox(
                sandboxId,
                connectionConfig,
                factory,
                lifecycleBaseUrl,
                execdBaseUrl,
                loggerFactory,
                httpClientProvider,
                sandboxes,
                execdStack.Commands,
                execdStack.Files,
                execdStack.Health,
                execdStack.Metrics,
                execdStack.Isolation,
                egress,
                credentialVault,
                effectiveOrigin,
                diagnosticService);

            if (!skipHealthCheck)
            {
                logger.LogDebug("Waiting for sandbox readiness: {SandboxId}", sandboxId);
                // Reuse the endpoint budget so the ready timeout covers
                // publication + health check once, mirroring ConnectAsync
                // (WaitUntilReadyAsync would stack a second fresh budget).
                await sandbox.CheckReadinessAsync(budget, interval, healthCheck).ConfigureAwait(false);
            }

            LifecycleMetricsReporter.ReportSandboxCreate(
                connectionConfig,
                sandboxId: sandboxId,
                image: startupSource,
                createDurationMs: createStopwatch.ElapsedMilliseconds,
                success: true,
                loggerFactory);

            return sandbox;
        }
        catch (Exception ex)
        {
            if (sandboxId != null)
            {
                try
                {
                    await sandboxes.DeleteSandboxAsync(sandboxId, CancellationToken.None).ConfigureAwait(false);
                }
                catch (Exception cleanupEx)
                {
                    // Best-effort zombie cleanup; never mask the create error,
                    // but make the failure diagnosable.
                    logger.LogError(cleanupEx, "Failed to clean up sandbox {SandboxId} after creation failure", sandboxId);
                }
            }

            LifecycleMetricsReporter.ReportSandboxCreate(
                connectionConfig,
                sandboxId: sandboxId,
                image: startupSource,
                createDurationMs: createStopwatch.ElapsedMilliseconds,
                success: false,
                loggerFactory);

            httpClientProvider.Dispose();
            logger.LogError(ex, "Sandbox create flow failed");
            throw;
        }
    }

    /// <summary>
    /// Connects to an existing sandbox.
    /// </summary>
    /// <returns>The connected sandbox.</returns>
    /// <exception cref="InvalidArgumentException">Thrown when request options are invalid.</exception>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    /// <exception cref="SandboxReadyTimeoutException">Thrown when readiness checks exceed timeout.</exception>
    /// <exception cref="SandboxException">Thrown when sandbox connection fails.</exception>
    public static async Task<Sandbox> ConnectAsync(
        SandboxConnectOptions options,
        CancellationToken cancellationToken = default)
    {
        if (options == null || string.IsNullOrWhiteSpace(options.SandboxId))
        {
            throw new InvalidArgumentException("SandboxId must be specified.");
        }
        var connectionConfig = options.ConnectionConfig ?? new ConnectionConfig();
        var loggerFactory = options.Diagnostics?.LoggerFactory ?? NullLoggerFactory.Instance;
        var logger = loggerFactory.CreateLogger("OpenSandbox.Sandbox");
        var lifecycleBaseUrl = connectionConfig.GetBaseUrl();
        var adapterFactory = options.AdapterFactory ?? DefaultAdapterFactory.Create();
        var httpClientProvider = new HttpClientProvider(connectionConfig, loggerFactory);
        logger.LogInformation("Connecting to sandbox: {SandboxId}", options.SandboxId);

        ISandboxes sandboxes;
        IDiagnostics? diagnostics;
        try
        {
            var lifecycleStack = adapterFactory.CreateLifecycleStack(new CreateLifecycleStackOptions
            {
                ConnectionConfig = connectionConfig,
                LifecycleBaseUrl = lifecycleBaseUrl,
                HttpClientProvider = httpClientProvider,
                LoggerFactory = loggerFactory
            });
            sandboxes = lifecycleStack.Sandboxes;
            diagnostics = lifecycleStack.Diagnostics;
        }
        catch (Exception ex)
        {
            logger.LogError(ex, "Failed to initialize lifecycle adapters while connecting sandbox");
            httpClientProvider.Dispose();
            throw;
        }

        using var budget = new ReadinessBudget(options.ReadyTimeoutSeconds ?? Constants.DefaultReadyTimeoutSeconds, cancellationToken);
        var interval = options.HealthCheckPollingInterval ?? Constants.DefaultHealthCheckPollingIntervalMillis;
        try
        {
            var endpoint = await budget.Endpoint(token => sandboxes.GetSandboxEndpointAsync(
                options.SandboxId,
                Constants.DefaultExecdPort,
                connectionConfig.UseServerProxy,
                token), interval).ConfigureAwait(false);
            var protocol = connectionConfig.Protocol == ConnectionProtocol.Https ? "https" : "http";
            var execdBaseUrl = $"{protocol}://{endpoint.EndpointAddress}";
            var execdHeaders = DefaultAdapterFactory.BuildDataPlaneHeaders(connectionConfig, endpoint.Headers);

            var execdStack = adapterFactory.CreateExecdStack(new CreateExecdStackOptions
            {
                ConnectionConfig = connectionConfig,
                ExecdBaseUrl = execdBaseUrl,
                ExecdHeaders = execdHeaders,
                HttpClientProvider = httpClientProvider,
                LoggerFactory = loggerFactory
            });

            // Template-backed (fsb) sandboxes have no sandbox-side egress
            // sidecar: policy operations go through the lifecycle control
            // plane, and the egress sidecar endpoint is never resolved.
            var origin = endpoint.Origin ?? SandboxOrigin.Unknown;
            IEgress egress;
            ICredentialVault? credentialVault;
            if (origin == SandboxOrigin.Template)
            {
                logger.LogInformation(
                    "Sandbox {SandboxId} is template-backed; routing egress policy through the lifecycle control plane",
                    options.SandboxId);
                var policyStack = adapterFactory.CreateNetworkPolicyStack(new CreateNetworkPolicyStackOptions
                {
                    ConnectionConfig = connectionConfig,
                    LifecycleBaseUrl = lifecycleBaseUrl,
                    SandboxId = options.SandboxId,
                    HttpClientProvider = httpClientProvider,
                    LoggerFactory = loggerFactory
                });
                egress = policyStack.Egress;
                credentialVault = policyStack.CredentialVault;
            }
            else
            {
                var egressEndpoint = await budget.Endpoint(token => sandboxes.GetSandboxEndpointAsync(
                    options.SandboxId,
                    Constants.DefaultEgressPort,
                    connectionConfig.UseServerProxy,
                    token), interval).ConfigureAwait(false);
                var egressBaseUrl = $"{protocol}://{egressEndpoint.EndpointAddress}";
                var egressHeaders = DefaultAdapterFactory.BuildDataPlaneHeaders(connectionConfig, egressEndpoint.Headers);

                var egressStack = adapterFactory.CreateEgressStack(new CreateEgressStackOptions
                {
                    ConnectionConfig = connectionConfig,
                    EgressBaseUrl = egressBaseUrl,
                    EgressHeaders = egressHeaders,
                    HttpClientProvider = httpClientProvider,
                    LoggerFactory = loggerFactory
                });
                egress = egressStack.Egress;
                credentialVault = egressStack.CredentialVault;
            }

            var sandbox = new Sandbox(
                options.SandboxId,
                connectionConfig,
                adapterFactory,
                lifecycleBaseUrl,
                execdBaseUrl,
                loggerFactory,
                httpClientProvider,
                sandboxes,
                execdStack.Commands,
                execdStack.Files,
                execdStack.Health,
                execdStack.Metrics,
                execdStack.Isolation,
                egress,
                credentialVault,
                origin,
                diagnostics);

            if (!options.SkipHealthCheck)
            {
                await sandbox.CheckReadinessAsync(budget, interval, options.HealthCheck).ConfigureAwait(false);
            }

            return sandbox;
        }
        catch (Exception ex)
        {
            logger.LogError(ex, "Sandbox connect flow failed: {SandboxId}", options.SandboxId);
            httpClientProvider.Dispose();
            throw;
        }
    }

    private static void ValidateResumeReadinessTimeout(int? readyTimeoutSeconds)
    {
        if (readyTimeoutSeconds is <= 0)
        {
            throw new InvalidArgumentException($"ReadyTimeoutSeconds must be positive when resuming a sandbox, got: {readyTimeoutSeconds}.");
        }
    }

    /// <summary>
    /// Resumes a paused sandbox by ID.
    /// </summary>
    /// <returns>The resumed sandbox.</returns>
    /// <exception cref="InvalidArgumentException">Thrown when request options are invalid.</exception>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    /// <exception cref="SandboxReadyTimeoutException">Thrown when readiness checks exceed timeout.</exception>
    /// <exception cref="SandboxException">Thrown when sandbox resume fails.</exception>
    public static async Task<Sandbox> ResumeAsync(
        SandboxConnectOptions options,
        CancellationToken cancellationToken = default)
    {
        if (options == null || string.IsNullOrWhiteSpace(options.SandboxId))
        {
            throw new InvalidArgumentException("SandboxId must be specified.");
        }
        ValidateResumeReadinessTimeout(options.ReadyTimeoutSeconds);

        var connectionConfig = options.ConnectionConfig ?? new ConnectionConfig();
        var loggerFactory = options.Diagnostics?.LoggerFactory ?? NullLoggerFactory.Instance;
        var logger = loggerFactory.CreateLogger("OpenSandbox.Sandbox");
        var lifecycleBaseUrl = connectionConfig.GetBaseUrl();
        var adapterFactory = options.AdapterFactory ?? DefaultAdapterFactory.Create();
        var httpClientProvider = new HttpClientProvider(connectionConfig, loggerFactory);
        logger.LogInformation("Resuming sandbox: {SandboxId}", options.SandboxId);

        try
        {
            var lifecycleStack = adapterFactory.CreateLifecycleStack(new CreateLifecycleStackOptions
            {
                ConnectionConfig = connectionConfig,
                LifecycleBaseUrl = lifecycleBaseUrl,
                HttpClientProvider = httpClientProvider,
                LoggerFactory = loggerFactory
            });

            await lifecycleStack.Sandboxes.ResumeWithLifetimeAsync(options.SandboxId, options.TimeoutSeconds, cancellationToken).ConfigureAwait(false);
            return await ConnectAsync(options, cancellationToken).ConfigureAwait(false);
        }
        finally
        {
            httpClientProvider.Dispose();
        }
    }

    /// <summary>
    /// Gets information about this sandbox.
    /// </summary>
    /// <returns>The sandbox information.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task<SandboxInfo> GetInfoAsync(CancellationToken cancellationToken = default)
    {
        return _sandboxes.GetSandboxAsync(Id, cancellationToken);
    }

    /// <summary>Gets this sandbox's backend routing context.</summary>
    public Task<DiagnosticContext> GetDiagnosticContextAsync(CancellationToken cancellationToken = default) =>
        Diagnostics.GetContextAsync(Id, cancellationToken);

    /// <summary>Gets this sandbox's scoped diagnostic log descriptor.</summary>
    public Task<DiagnosticContent> GetDiagnosticLogsAsync(string scope, CancellationToken cancellationToken = default) =>
        Diagnostics.GetLogsAsync(Id, scope, cancellationToken);

    /// <summary>Gets this sandbox's scoped diagnostic event descriptor.</summary>
    public Task<DiagnosticContent> GetDiagnosticEventsAsync(string scope, CancellationToken cancellationToken = default) =>
        Diagnostics.GetEventsAsync(Id, scope, cancellationToken);

    /// <summary>
    /// Patches metadata for this sandbox.
    /// </summary>
    /// <param name="patch">Metadata merge patch. Non-null values add or replace keys; null values delete keys.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>The current sandbox information after applying the patch.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task<SandboxInfo> PatchMetadataAsync(
        IReadOnlyDictionary<string, string?> patch,
        CancellationToken cancellationToken = default)
    {
        return _sandboxes.PatchSandboxMetadataAsync(Id, patch, cancellationToken);
    }

    /// <summary>
    /// Checks if the sandbox is healthy.
    /// </summary>
    /// <returns>True if healthy, false otherwise.</returns>
    public async Task<bool> IsHealthyAsync(CancellationToken cancellationToken = default)
    {
        try
        {
            return await Health.PingAsync(cancellationToken).ConfigureAwait(false);
        }
        catch (Exception ex)
        {
            _logger.LogDebug(ex, "Health check failed for sandbox {SandboxId}", Id);
            return false;
        }
    }

    /// <summary>
    /// Gets the current resource metrics.
    /// </summary>
    /// <returns>The sandbox metrics.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task<SandboxMetrics> GetMetricsAsync(CancellationToken cancellationToken = default)
    {
        return Metrics.GetMetricsAsync(cancellationToken);
    }

    /// <summary>
    /// Pauses the sandbox.
    /// </summary>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task PauseAsync(CancellationToken cancellationToken = default)
    {
        (_sandboxes as Adapters.SandboxesAdapter)?.InvalidateEndpointCache(Id);
        return _sandboxes.PauseSandboxAsync(Id, cancellationToken);
    }

    /// <summary>
    /// Pauses the sandbox with optional pre-pause memory reclamation.
    /// </summary>
    /// <param name="optimize">Request best-effort pre-pause memory reclamation (Fast Sandbox).</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task PauseAsync(bool optimize, CancellationToken cancellationToken = default)
    {
        (_sandboxes as Adapters.SandboxesAdapter)?.InvalidateEndpointCache(Id);
        return _sandboxes.PauseWithOptionsAsync(Id, optimize, cancellationToken);
    }

    /// <summary>
    /// Resumes this paused sandbox and returns a fresh, connected instance.
    /// </summary>
    /// <param name="options">Optional resume options.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>A new sandbox instance with refreshed connections.</returns>
    /// <exception cref="InvalidArgumentException">Thrown when the readiness timeout is not positive.</exception>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    /// <exception cref="SandboxReadyTimeoutException">Thrown when readiness checks exceed timeout.</exception>
    /// <exception cref="SandboxException">Thrown when sandbox resume fails.</exception>
    public async Task<Sandbox> ResumeAsync(
        SandboxResumeOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        ValidateResumeReadinessTimeout(options?.ReadyTimeoutSeconds);
        await _sandboxes.ResumeWithLifetimeAsync(Id, options?.TimeoutSeconds, cancellationToken).ConfigureAwait(false);

        return await ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = Id,
            ConnectionConfig = ConnectionConfig,
            Diagnostics = new SdkDiagnosticsOptions
            {
                LoggerFactory = _loggerFactory
            },
            AdapterFactory = _adapterFactory,
            SkipHealthCheck = options?.SkipHealthCheck ?? false,
            ReadyTimeoutSeconds = options?.ReadyTimeoutSeconds,
            HealthCheckPollingInterval = options?.HealthCheckPollingInterval
        }, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Requests irreversible sandbox termination.
    /// Completes when deletion is accepted; runtime cleanup may continue afterward.
    /// </summary>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task KillAsync(CancellationToken cancellationToken = default)
    {
        (_sandboxes as Adapters.SandboxesAdapter)?.InvalidateEndpointCache(Id);
        return _sandboxes.DeleteSandboxAsync(Id, cancellationToken);
    }

    /// <summary>
    /// Sets the sandbox expiration to the current time plus timeoutSeconds.
    /// This may shorten or extend the remaining lifetime. The creation-time
    /// server timeout limit does not apply.
    /// </summary>
    /// <param name="timeoutSeconds">The new timeout in seconds from now.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>The renewal response.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task<RenewSandboxExpirationResponse> RenewAsync(
        int timeoutSeconds,
        CancellationToken cancellationToken = default)
    {
        var expiresAt = DateTime.UtcNow.AddSeconds(timeoutSeconds).ToString("O");
        return _sandboxes.RenewSandboxExpirationAsync(Id, new RenewSandboxExpirationRequest
        {
            ExpiresAt = expiresAt
        }, cancellationToken);
    }

    /// <summary>
    /// Creates a persistent snapshot from this sandbox.
    /// </summary>
    /// <param name="name">Optional snapshot name.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    public Task<SnapshotInfo> CreateSnapshotAsync(
        string? name = null,
        CancellationToken cancellationToken = default)
    {
        return _sandboxes.CreateSnapshotAsync(
            Id,
            new CreateSnapshotRequest { Name = name },
            cancellationToken);
    }

    /// <summary>
    /// Creates a snapshot with an explicit mode.
    /// </summary>
    /// <param name="name">Optional snapshot name.</param>
    /// <param name="mode">
    /// What the snapshot persists: see <see cref="SnapshotModes"/>. Null lets the server apply its
    /// default ("full"). <see cref="SnapshotModes.RootfsOnly"/> requires the fast-sandbox backend;
    /// restoring it cold-boots a fresh sandbox.
    /// </param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <remarks>
    /// Deliberately a distinct method (not an overload of <see cref="CreateSnapshotAsync"/>):
    /// a mode parameter inserted next to the published <c>string?</c>/<c>CancellationToken</c>
    /// signatures makes positional calls such as <c>CreateSnapshotAsync(null)</c> or
    /// <c>CreateSnapshotAsync(name, default)</c> ambiguous on recompilation.
    /// </remarks>
    public Task<SnapshotInfo> CreateSnapshotWithModeAsync(
        string? name,
        string? mode,
        CancellationToken cancellationToken = default)
    {
        return _sandboxes.CreateSnapshotAsync(
            Id,
            new CreateSnapshotRequest { Name = name, Mode = mode },
            cancellationToken);
    }

    /// <summary>
    /// Gets current egress policy for this sandbox.
    /// </summary>
    /// <returns>The current egress policy.</returns>
    public async Task<NetworkPolicy> GetEgressPolicyAsync(CancellationToken cancellationToken = default)
    {
        return await _egress.GetPolicyAsync(cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Replaces matching (case-insensitive target, sorted ports) scopes; first patch rule wins, defaultAction stays.
    /// </summary>
    /// <param name="rules">Patch egress rules payload.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    public async Task PatchEgressRulesAsync(
        IReadOnlyList<NetworkRule> rules,
        CancellationToken cancellationToken = default)
    {
        await _egress.PatchRulesAsync(rules, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Deletes rules by target (domain, wildcard, IP, CIDR, or empty for port-only rules); misses and defaultAction are unchanged.
    /// </summary>
    public async Task DeleteEgressRulesAsync(
        IReadOnlyList<string> targets,
        CancellationToken cancellationToken = default)
    {
        await _egress.DeleteRulesAsync(targets, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Creates a sandbox-local Credential Vault.
    /// </summary>
    /// <param name="credentials">Credentials to create.</param>
    /// <param name="bindings">Bindings to create.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>Sanitized Credential Vault state.</returns>
    public async Task<CredentialVaultState> CreateCredentialVaultAsync(
        IReadOnlyList<Credential> credentials,
        IReadOnlyList<CredentialBinding> bindings,
        CancellationToken cancellationToken = default)
    {
        return await CredentialVault.CreateAsync(credentials, bindings, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Gets sanitized Credential Vault state.
    /// </summary>
    /// <returns>Sanitized Credential Vault state.</returns>
    public async Task<CredentialVaultState> GetCredentialVaultAsync(CancellationToken cancellationToken = default)
    {
        return await CredentialVault.GetAsync(cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Atomically patches sandbox-local credentials and bindings.
    /// </summary>
    /// <param name="request">Patch request.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>Sanitized Credential Vault state.</returns>
    public async Task<CredentialVaultState> PatchCredentialVaultAsync(
        CredentialVaultPatchRequest request,
        CancellationToken cancellationToken = default)
    {
        return await CredentialVault.PatchAsync(request, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Deletes the sandbox-local Credential Vault.
    /// </summary>
    public async Task DeleteCredentialVaultAsync(CancellationToken cancellationToken = default)
    {
        await CredentialVault.DeleteAsync(cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Lists sanitized credential metadata.
    /// </summary>
    /// <returns>Sanitized credential metadata.</returns>
    public async Task<IReadOnlyList<CredentialMetadata>> ListCredentialVaultCredentialsAsync(
        CancellationToken cancellationToken = default)
    {
        return await CredentialVault.ListCredentialsAsync(cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Gets sanitized metadata for one credential.
    /// </summary>
    /// <param name="name">Credential name.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>Sanitized credential metadata.</returns>
    public async Task<CredentialMetadata> GetCredentialVaultCredentialAsync(
        string name,
        CancellationToken cancellationToken = default)
    {
        return await CredentialVault.GetCredentialAsync(name, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Lists sanitized binding metadata.
    /// </summary>
    /// <returns>Sanitized binding metadata.</returns>
    public async Task<IReadOnlyList<CredentialBindingMetadata>> ListCredentialVaultBindingsAsync(
        CancellationToken cancellationToken = default)
    {
        return await CredentialVault.ListBindingsAsync(cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Gets sanitized metadata for one binding.
    /// </summary>
    /// <param name="name">Binding name.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>Sanitized binding metadata.</returns>
    public async Task<CredentialBindingMetadata> GetCredentialVaultBindingAsync(
        string name,
        CancellationToken cancellationToken = default)
    {
        return await CredentialVault.GetBindingAsync(name, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>
    /// Gets the endpoint for a port.
    /// </summary>
    /// <returns>The endpoint information.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task<Endpoint> GetEndpointAsync(int port, CancellationToken cancellationToken = default)
    {
        return _sandboxes.GetSandboxEndpointAsync(Id, port, ConnectionConfig.UseServerProxy, cancellationToken);
    }

    /// <summary>
    /// Gets a signed endpoint for a port with an OSEP-0011 route token.
    /// </summary>
    /// <param name="port">The port number.</param>
    /// <param name="expires">Unix epoch seconds for the signed route token expiry.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>The endpoint information.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public Task<Endpoint> GetSignedEndpointAsync(int port, long expires, CancellationToken cancellationToken = default)
    {
        return _sandboxes.GetSignedSandboxEndpointAsync(Id, port, expires, ConnectionConfig.UseServerProxy, cancellationToken);
    }

    /// <summary>
    /// Gets the endpoint URL for a port.
    /// </summary>
    /// <returns>The endpoint URL.</returns>
    /// <exception cref="SandboxApiException">Thrown when the sandbox API returns an error.</exception>
    public async Task<string> GetEndpointUrlAsync(int port, CancellationToken cancellationToken = default)
    {
        var endpoint = await GetEndpointAsync(port, cancellationToken).ConfigureAwait(false);
        var protocol = ConnectionConfig.Protocol == ConnectionProtocol.Https ? "https" : "http";
        return $"{protocol}://{endpoint.EndpointAddress}";
    }

    /// <summary>
    /// Waits until the sandbox is ready.
    /// </summary>
    /// <exception cref="SandboxApiException">Thrown when the built-in health probe receives an HTTP 401 or 403 response.</exception>
    /// <exception cref="SandboxReadyTimeoutException">Thrown when readiness checks exceed timeout.</exception>
    /// <exception cref="OperationCanceledException">Thrown when <paramref name="cancellationToken"/> is canceled.</exception>
    public async Task WaitUntilReadyAsync(
        WaitUntilReadyOptions options,
        CancellationToken cancellationToken = default)
    {
        using var budget = new ReadinessBudget(options.ReadyTimeoutSeconds, cancellationToken);
        await CheckReadinessAsync(budget, options.PollingIntervalMillis, options.HealthCheck).ConfigureAwait(false);
    }

    private async Task CheckReadinessAsync(ReadinessBudget budget, int interval, Func<Sandbox, Task<bool>>? healthCheck)
    {
        budget.HealthContext($"domain={ConnectionConfig.Domain}, useServerProxy={ConnectionConfig.UseServerProxy}");
        while (true)
        {
            try
            {
                budget.Attempt();
                var healthy = await budget.Run(token => healthCheck != null
                    ? healthCheck(this) : Health.PingAsync(token)).ConfigureAwait(false);
                if (healthy) return;
                budget.Record(null);
            }
            catch (Exception error)
            {
                // Custom checks retry until the deadline because application auth may still be starting up.
                if (healthCheck == null && ReadinessBudget.IsReadinessAuthError(error))
                {
                    throw;
                }
                budget.Remaining();
                budget.Record(error);
            }
            await budget.Pause(interval).ConfigureAwait(false);
        }
    }

    /// <summary>
    /// Releases resources used by this sandbox instance.
    /// </summary>
    public ValueTask DisposeAsync()
    {
        if (_disposed)
        {
            return default;
        }

        _disposed = true;
        _logger.LogDebug("Disposing sandbox resources: {SandboxId}", Id);
        _httpClientProvider.Dispose();
        return default;
    }

    private static void ValidateHostPaths(IEnumerable<Volume>? volumes)
    {
        if (volumes == null)
        {
            return;
        }

        foreach (var volume in volumes)
        {
            var hostPath = volume.Host?.Path;
            if (hostPath != null && !HostPathPattern.IsMatch(hostPath))
            {
                throw new InvalidArgumentException(
                    "Host path must be an absolute path starting with '/' or a Windows drive letter (e.g. 'C:\\' or 'D:/')");
            }
        }
    }

    internal static IReadOnlyDictionary<string, string> MergeHeaders(
        IReadOnlyDictionary<string, string> baseHeaders,
        IReadOnlyDictionary<string, string>? overrideHeaders)
    {
        var merged = baseHeaders.ToDictionary(header => header.Key, header => header.Value);
        if (overrideHeaders != null)
        {
            foreach (var header in overrideHeaders)
            {
                merged[header.Key] = header.Value;
            }
        }

        return merged;
    }

    private sealed class UnavailableCredentialVault : ICredentialVault
    {
        private const string Message =
            "Credential Vault is not available for this adapter factory. Provide EgressStack.CredentialVault to use Credential Vault with a custom adapter.";

        public Task<CredentialVaultState> CreateAsync(
            IReadOnlyList<Credential> credentials,
            IReadOnlyList<CredentialBinding> bindings,
            CancellationToken cancellationToken = default) =>
            Task.FromException<CredentialVaultState>(CreateException());

        public Task<CredentialVaultState> GetAsync(CancellationToken cancellationToken = default) =>
            Task.FromException<CredentialVaultState>(CreateException());

        public Task<CredentialVaultState> PatchAsync(
            CredentialVaultPatchRequest request,
            CancellationToken cancellationToken = default) =>
            Task.FromException<CredentialVaultState>(CreateException());

        public Task DeleteAsync(CancellationToken cancellationToken = default) =>
            Task.FromException(CreateException());

        public Task<IReadOnlyList<CredentialMetadata>> ListCredentialsAsync(CancellationToken cancellationToken = default) =>
            Task.FromException<IReadOnlyList<CredentialMetadata>>(CreateException());

        public Task<CredentialMetadata> GetCredentialAsync(
            string name,
            CancellationToken cancellationToken = default) =>
            Task.FromException<CredentialMetadata>(CreateException());

        public Task<IReadOnlyList<CredentialBindingMetadata>> ListBindingsAsync(CancellationToken cancellationToken = default) =>
            Task.FromException<IReadOnlyList<CredentialBindingMetadata>>(CreateException());

        public Task<CredentialBindingMetadata> GetBindingAsync(
            string name,
            CancellationToken cancellationToken = default) =>
            Task.FromException<CredentialBindingMetadata>(CreateException());

        private static InvalidArgumentException CreateException() => new(Message);
    }
}
