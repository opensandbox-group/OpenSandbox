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

using System.Net.Security;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Text.Json;
using Microsoft.IdentityModel.Tokens;

namespace OpenSandbox.ResolverAuth;

public sealed class JwksTransportResponse
{
    public JwksTransportResponse(int statusCode, byte[] body)
    {
        StatusCode = statusCode;
        Body = body ?? throw new ArgumentNullException(nameof(body));
    }

    public int StatusCode { get; }
    public byte[] Body { get; }
}

public delegate Task<JwksTransportResponse> JwksTransport(
    string url,
    TimeSpan timeout,
    CancellationToken cancellationToken);

public sealed class JwksFetchException : Exception
{
    public JwksFetchException(string message, Exception? innerException = null)
        : base(message, innerException)
    {
    }
}

public sealed class CredentialVaultCallerAuthOptions
{
    public string JwksBase { get; set; } = string.Empty;
    public string ExpectedAudience { get; set; } = string.Empty;
    public string ExpectedIssuer { get; set; } = ResolverAuthVerifier.DefaultIssuer;
    public IEnumerable<string>? AllowedPools { get; set; }
    public IEnumerable<string>? AllowedAlgs { get; set; }
    public string? CaCertPem { get; set; }
    public string? CaCertFile { get; set; }
    public X509Certificate2Collection? CaCertificates { get; set; }
    public JwksTransport? Transport { get; set; }
    public Func<DateTimeOffset>? Now { get; set; }
    public TimeSpan MaxCacheAge { get; set; } = JwksClient.DefaultMaxCacheAge;
    public TimeSpan NegativeTtl { get; set; } = JwksClient.DefaultNegativeTtl;
    public TimeSpan FetchTimeout { get; set; } = JwksClient.DefaultFetchTimeout;
    public int CacheCap { get; set; } = JwksClient.DefaultCacheCap;
    public int MaxConcurrentFetches { get; set; } = JwksClient.DefaultMaxConcurrentFetches;
}

internal sealed class BoundedTtlCache<TValue>
{
    private readonly struct Entry
    {
        public Entry(string key, TValue value, DateTimeOffset expiresAt)
        {
            Key = key;
            Value = value;
            ExpiresAt = expiresAt;
        }

        public string Key { get; }
        public TValue Value { get; }
        public DateTimeOffset ExpiresAt { get; }
    }

    private readonly int _capacity;
    private readonly Func<DateTimeOffset> _now;
    private readonly Dictionary<string, LinkedListNode<Entry>> _map = new(StringComparer.Ordinal);
    private readonly LinkedList<Entry> _lru = new();

    public BoundedTtlCache(int capacity, Func<DateTimeOffset> now)
    {
        _capacity = capacity;
        _now = now;
    }

    public bool TryGetValue(string key, out TValue value)
    {
        if (!_map.TryGetValue(key, out var node))
        {
            value = default!;
            return false;
        }

        if (_now() >= node.Value.ExpiresAt)
        {
            _lru.Remove(node);
            _map.Remove(key);
            value = default!;
            return false;
        }

        _lru.Remove(node);
        _lru.AddFirst(node);
        value = node.Value.Value;
        return true;
    }

    public void Set(string key, TValue value, TimeSpan ttl)
    {
        if (ttl <= TimeSpan.Zero)
        {
            Remove(key);
            return;
        }

        var expiresAt = _now() + ttl;
        if (_map.TryGetValue(key, out var existing))
        {
            _lru.Remove(existing);
            _map.Remove(key);
        }
        else if (_map.Count >= _capacity && _lru.Last is { } oldest)
        {
            _lru.RemoveLast();
            _map.Remove(oldest.Value.Key);
        }

        var node = new LinkedListNode<Entry>(new Entry(key, value, expiresAt));
        _lru.AddFirst(node);
        _map[key] = node;
    }

    public void Remove(string key)
    {
        if (_map.TryGetValue(key, out var node))
        {
            _lru.Remove(node);
            _map.Remove(key);
        }
    }

    public void Clear()
    {
        _lru.Clear();
        _map.Clear();
    }
}

/// <summary>
/// Bounded-caching RFC 7517 JWKS client backed by <see cref="JsonWebKeySet"/>.
/// </summary>
public sealed class JwksClient : IDisposable
{
    public static readonly TimeSpan DefaultMaxCacheAge = TimeSpan.FromMinutes(15);
    public static readonly TimeSpan DefaultNegativeTtl = TimeSpan.FromMinutes(5);
    public static readonly TimeSpan DefaultFetchTimeout = TimeSpan.FromSeconds(5);
    public const int DefaultCacheCap = 4096;
    public const int DefaultMaxConcurrentFetches = 16;

    private const int MaxJwksResponseBytes = 1024 * 1024;
    private readonly VerifierConfig _config;
    private readonly HttpClient? _ownedHttpClient;
    private readonly X509Certificate2Collection? _ownedCerts;
    private readonly JwksTransport _transport;
    private readonly Func<DateTimeOffset> _now;
    private readonly TimeSpan _maxCacheAge;
    private readonly TimeSpan _negativeTtl;
    private readonly TimeSpan _fetchTimeout;

    private readonly object _lock = new();
    private readonly BoundedTtlCache<JsonWebKey> _keys;
    private readonly BoundedTtlCache<bool> _misses;
    private readonly Dictionary<string, Task<JsonWebKey?>> _inflight = new(StringComparer.Ordinal);
    private readonly SemaphoreSlim _fetchSemaphore;
    private int _totalFetches;
    private bool _disposed;

    public JwksClient(VerifierConfig config, CredentialVaultCallerAuthOptions? options = null)
    {
        _config = config ?? throw new ArgumentNullException(nameof(config));
        if (!config.JwksBase.StartsWith("https://", StringComparison.Ordinal) ||
            config.JwksBase.IndexOf('?') >= 0 ||
            config.JwksBase.IndexOf('#') >= 0 ||
            !Uri.TryCreate(config.JwksBase, UriKind.Absolute, out var jwksUri) ||
            !string.Equals(jwksUri.Scheme, Uri.UriSchemeHttps, StringComparison.Ordinal) ||
            !string.IsNullOrEmpty(jwksUri.UserInfo) ||
            !string.IsNullOrEmpty(jwksUri.Query) ||
            !string.IsNullOrEmpty(jwksUri.Fragment) ||
            string.IsNullOrEmpty(jwksUri.DnsSafeHost))
        {
            throw new ArgumentException("jwksBase must be a valid https:// URL without userinfo, query, or fragment; TLS verification is never disabled", nameof(config));
        }

        var cacheCap = options?.CacheCap ?? DefaultCacheCap;
        var maxConcurrent = options?.MaxConcurrentFetches ?? DefaultMaxConcurrentFetches;
        _maxCacheAge = options?.MaxCacheAge ?? DefaultMaxCacheAge;
        _negativeTtl = options?.NegativeTtl ?? DefaultNegativeTtl;
        _fetchTimeout = options?.FetchTimeout ?? DefaultFetchTimeout;
        if (cacheCap < 1 || maxConcurrent < 1 || _maxCacheAge < TimeSpan.Zero || _negativeTtl < TimeSpan.Zero || _fetchTimeout <= TimeSpan.Zero)
        {
            throw new ArgumentOutOfRangeException(nameof(options), "invalid cache/timeout/concurrency configuration");
        }

        _now = options?.Now ?? (() => DateTimeOffset.UtcNow);
        _keys = new BoundedTtlCache<JsonWebKey>(cacheCap, _now);
        _misses = new BoundedTtlCache<bool>(cacheCap, _now);
        _fetchSemaphore = new SemaphoreSlim(maxConcurrent, maxConcurrent);

        if (options?.Transport is not null)
        {
            _transport = options.Transport;
        }
        else
        {
            _ownedHttpClient = BuildVerifiedHttpClient(options?.CaCertPem, options?.CaCertFile, options?.CaCertificates, out _ownedCerts);
            _transport = FetchViaHttpClientAsync;
        }
    }

    public VerifierConfig Config => _config;
    public int FetchCount => Volatile.Read(ref _totalFetches);

    public void Dispose()
    {
        lock (_lock)
        {
            if (_disposed)
            {
                return;
            }

            _disposed = true;
            _keys.Clear();
            _misses.Clear();
        }

        _ownedHttpClient?.Dispose();
        if (_ownedCerts is not null)
        {
            foreach (var cert in _ownedCerts)
            {
                cert.Dispose();
            }
        }

        _fetchSemaphore.Dispose();
    }

    public async Task<string> VerifyAsync(
        string credential,
        string documentSubject,
        long? nowEpochSeconds = null,
        CancellationToken cancellationToken = default)
    {
        var precheck = ResolverAuthVerifier.PrecheckCredentialHeader(credential, documentSubject, _config);
        JsonWebKey? jwk;
        try
        {
            jwk = await GetKeyForKidAsync(precheck.ParsedKid.Raw, cancellationToken).ConfigureAwait(false);
        }
        catch (VerifyException)
        {
            throw;
        }
        catch (JwksFetchException ex)
        {
            throw new VerifyException(ResolverAuthVerifier.ErrUnknownKid, ex.Message, ex);
        }

        return await ResolverAuthVerifier.VerifyPrecheckedCredentialAsync(
            precheck,
            credential,
            jwk,
            documentSubject,
            _config,
            nowEpochSeconds ?? _now().ToUnixTimeSeconds()).ConfigureAwait(false);
    }

    private async Task<JsonWebKey?> GetKeyForKidAsync(string kid, CancellationToken cancellationToken)
    {
        if (!ResolverAuthVerifier.IsValidKid(kid))
        {
            throw new VerifyException(ResolverAuthVerifier.ErrKidGrammar, "kid does not match grammar");
        }

        Task<JsonWebKey?> flightTask;
        TaskCompletionSource<JsonWebKey?>? ownerTcs = null;
        lock (_lock)
        {
            if (_disposed)
            {
                throw new ObjectDisposedException(nameof(JwksClient));
            }

            if (_keys.TryGetValue(kid, out var cached))
            {
                return cached;
            }

            if (_misses.TryGetValue(kid, out _))
            {
                return null;
            }

            if (!_inflight.TryGetValue(kid, out flightTask!))
            {
                ownerTcs = new TaskCompletionSource<JsonWebKey?>(TaskCreationOptions.RunContinuationsAsynchronously);
                flightTask = ownerTcs.Task;
                _inflight[kid] = flightTask;
            }
        }

        if (ownerTcs is not null)
        {
            _ = RunFetchAsync(kid, ownerTcs);
        }

        if (!cancellationToken.CanBeCanceled)
        {
            return await flightTask.ConfigureAwait(false);
        }

        var cancelTcs = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        using (cancellationToken.Register(() => cancelTcs.TrySetResult(true)))
        {
            if (await Task.WhenAny(flightTask, cancelTcs.Task).ConfigureAwait(false) != flightTask)
            {
                throw new JwksFetchException("JWKS fetch canceled", new OperationCanceledException(cancellationToken));
            }
        }

        return await flightTask.ConfigureAwait(false);
    }

    private async Task RunFetchAsync(string kid, TaskCompletionSource<JsonWebKey?> tcs)
    {
        try
        {
            var result = await FetchKeyInternalAsync(kid).ConfigureAwait(false);
            RemoveInflight(kid, tcs.Task);
            tcs.TrySetResult(result);
        }
        catch (Exception ex)
        {
            RemoveInflight(kid, tcs.Task);
            tcs.TrySetException(ex);
        }
    }

    private void RemoveInflight(string kid, Task<JsonWebKey?> task)
    {
        lock (_lock)
        {
            if (_inflight.TryGetValue(kid, out var current) && ReferenceEquals(current, task))
            {
                _inflight.Remove(kid);
            }
        }
    }

    private async Task<JsonWebKey?> FetchKeyInternalAsync(string kid)
    {
        bool acquired;
        try
        {
            acquired = await _fetchSemaphore.WaitAsync(_fetchTimeout).ConfigureAwait(false);
        }
        catch (ObjectDisposedException ex)
        {
            throw new JwksFetchException("JWKS client disposed", ex);
        }

        if (!acquired)
        {
            throw new JwksFetchException("JWKS fetch concurrency budget exhausted");
        }

        JwksTransportResponse response;
        try
        {
            response = await _transport($"{_config.JwksBase.TrimEnd('/')}/jwks/{kid}", _fetchTimeout, CancellationToken.None)
                .ConfigureAwait(false);
        }
        catch (JwksFetchException)
        {
            Interlocked.Increment(ref _totalFetches);
            throw;
        }
        catch (Exception ex)
        {
            Interlocked.Increment(ref _totalFetches);
            throw new JwksFetchException($"JWKS fetch failed: {ex.Message}", ex);
        }
        finally
        {
            try
            {
                _fetchSemaphore.Release();
            }
            catch (ObjectDisposedException)
            {
                // Disposed while an unawaited background fetch completed.
            }
        }

        Interlocked.Increment(ref _totalFetches);
        if (response.StatusCode == 200)
        {
            var jwk = ParseJwks(response.Body, kid);
            lock (_lock)
            {
                if (!_disposed)
                {
                    _keys.Set(kid, jwk, _maxCacheAge);
                    _misses.Remove(kid);
                }
            }

            return jwk;
        }

        if (response.StatusCode == 404)
        {
            lock (_lock)
            {
                if (!_disposed)
                {
                    _misses.Set(kid, true, _negativeTtl);
                    _keys.Remove(kid);
                }
            }

            return null;
        }

        throw new JwksFetchException($"JWKS fetch returned HTTP {response.StatusCode}");
    }

    private static JsonWebKey ParseJwks(byte[] body, string kid)
    {
        var rawStr = Encoding.UTF8.GetString(body);
        JsonWebKeySet jwks;
        try
        {
            jwks = new JsonWebKeySet(rawStr);
        }
        catch (Exception ex)
        {
            throw new JwksFetchException("JWKS response is not a valid RFC 7517 JWKSet", ex);
        }

        var matches = jwks.Keys.Where(k => k.Kid == kid).ToList();
        if (matches.Count != 1 || matches[0].HasPrivateKey || matches[0].Kty != "EC" || matches[0].Crv != "P-521")
        {
            throw new JwksFetchException($"JWKS response must contain exactly one public EC P-521 key for kid '{kid}'");
        }

        try
        {
            ResolverAuthVerifier.ValidatePublicECP521Coordinates(matches[0]);
        }
        catch (Exception ex)
        {
            throw new JwksFetchException("JWKS entry is not a valid EC P-521 public key", ex);
        }

        using var doc = JsonDocument.Parse(body);
        foreach (var entry in doc.RootElement.GetProperty("keys").EnumerateArray())
        {
            if (entry.TryGetProperty("kid", out var kidEl) && kidEl.GetString() == kid)
            {
                if (entry.TryGetProperty("d", out _))
                {
                    throw new JwksFetchException("JWKS entry must not carry private coordinate d");
                }

                return matches[0];
            }
        }

        throw new JwksFetchException($"JWKS entry for kid '{kid}' not found");
    }

    private async Task<JwksTransportResponse> FetchViaHttpClientAsync(string url, TimeSpan timeout, CancellationToken ct)
    {
        using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        cts.CancelAfter(timeout);
        using var req = new HttpRequestMessage(HttpMethod.Get, url);
        using var resp = await _ownedHttpClient!.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, cts.Token).ConfigureAwait(false);
        using var stream = await resp.Content.ReadAsStreamAsync().ConfigureAwait(false);
        using var ms = new MemoryStream();
        var buf = new byte[8192];
        int read;
        while ((read = await stream.ReadAsync(buf, 0, buf.Length, cts.Token).ConfigureAwait(false)) > 0)
        {
            if (ms.Length + read > MaxJwksResponseBytes)
            {
                throw new JwksFetchException("JWKS response exceeded maximum allowed size");
            }

            ms.Write(buf, 0, read);
        }

        return new JwksTransportResponse((int)resp.StatusCode, ms.ToArray());
    }

    private static HttpClient BuildVerifiedHttpClient(
        string? caCertPem,
        string? caCertFile,
        X509Certificate2Collection? caCertificates,
        out X509Certificate2Collection? ownedCerts)
    {
        ownedCerts = null;
        var handler = new HttpClientHandler { AllowAutoRedirect = false };
        var roots = new X509Certificate2Collection();
        if (caCertificates is not null)
        {
            roots.AddRange(caCertificates);
        }

        var pem = (caCertPem ?? string.Empty) + "\n" + (!string.IsNullOrWhiteSpace(caCertFile) ? File.ReadAllText(caCertFile!, Encoding.UTF8) : string.Empty);
        if (!string.IsNullOrWhiteSpace(pem))
        {
            ownedCerts = LoadPemCertificates(pem);
            if (ownedCerts.Count == 0)
            {
                throw new ArgumentException("No X.509 certificates found in supplied CA PEM");
            }

            roots.AddRange(ownedCerts);
        }

        if (roots.Count > 0)
        {
            handler.ServerCertificateCustomValidationCallback = (_, cert, sslChain, errors) =>
                ValidatePinnedCertificate(cert, sslChain, errors, roots);
        }

        return new HttpClient(handler, disposeHandler: true) { Timeout = Timeout.InfiniteTimeSpan };
    }

    private static X509Certificate2Collection LoadPemCertificates(string pem)
    {
        var certs = new X509Certificate2Collection();
#if NET5_0_OR_GREATER
        certs.ImportFromPem(pem);
#else
        const string begin = "-----BEGIN CERTIFICATE-----";
        const string end = "-----END CERTIFICATE-----";
        var idx = 0;
        while ((idx = pem.IndexOf(begin, idx, StringComparison.Ordinal)) >= 0)
        {
            var start = idx + begin.Length;
            var stop = pem.IndexOf(end, start, StringComparison.Ordinal);
            if (stop < 0)
            {
                break;
            }

            var b64 = pem.Substring(start, stop - start).Replace("\r", string.Empty).Replace("\n", string.Empty).Trim();
            certs.Add(new X509Certificate2(Convert.FromBase64String(b64)));
            idx = stop + end.Length;
        }
#endif
        return certs;
    }

    private static bool ValidatePinnedCertificate(
        X509Certificate2? cert,
        X509Chain? sslChain,
        SslPolicyErrors errors,
        X509Certificate2Collection roots)
    {
        if (cert is null ||
            (errors & SslPolicyErrors.RemoteCertificateNotAvailable) != 0 ||
            (errors & SslPolicyErrors.RemoteCertificateNameMismatch) != 0)
        {
            return false;
        }

        using var chain = new X509Chain();
        chain.ChainPolicy.RevocationMode = X509RevocationMode.NoCheck;
        // Require TLS Web Server Authentication EKU (reject clientAuth-only certs signed by the pinned CA).
        chain.ChainPolicy.ApplicationPolicy.Add(new Oid("1.3.6.1.5.5.7.3.1"));

        // Preserve any intermediate certificates sent by the server during TLS handshake.
        if (sslChain is not null)
        {
            foreach (var elem in sslChain.ChainElements)
            {
                if (!elem.Certificate.RawData.SequenceEqual(cert.RawData))
                {
                    chain.ChainPolicy.ExtraStore.Add(elem.Certificate);
                }
            }
        }
#if NET5_0_OR_GREATER
        chain.ChainPolicy.TrustMode = X509ChainTrustMode.CustomRootTrust;
        chain.ChainPolicy.CustomTrustStore.AddRange(roots);
        return chain.Build(cert);
#else
        chain.ChainPolicy.ExtraStore.AddRange(roots);
        chain.ChainPolicy.VerificationFlags = X509VerificationFlags.AllowUnknownCertificateAuthority;
        if (!chain.Build(cert) || chain.ChainElements.Count == 0)
        {
            return false;
        }

        var rootRaw = chain.ChainElements[chain.ChainElements.Count - 1].Certificate.RawData;
        return roots.Cast<X509Certificate2>().Any(r => r.RawData.SequenceEqual(rootRaw));
#endif
    }
}

/// <summary>Primary resolver entry point for verifying OpenSandbox-Egress-Credential ES512 JWTs (OSEP-0025).</summary>
public sealed class CredentialVaultCallerAuth : IDisposable
{
    private readonly JwksClient _client;

    public CredentialVaultCallerAuth(CredentialVaultCallerAuthOptions options)
    {
        if (options is null)
        {
            throw new ArgumentNullException(nameof(options));
        }

        if (string.IsNullOrEmpty(options.ExpectedAudience))
        {
            throw new ArgumentException("ExpectedAudience is required", nameof(options));
        }

        Config = new VerifierConfig(
            options.JwksBase,
            options.ExpectedAudience,
            options.ExpectedIssuer,
            options.AllowedPools,
            options.AllowedAlgs);
        _client = new JwksClient(Config, options);
    }

    public VerifierConfig Config { get; }
    public int JwksFetchCount => _client.FetchCount;

    public Task<string> VerifyCallerAsync(
        string credential,
        string documentSubject,
        long? nowEpochSeconds = null,
        CancellationToken cancellationToken = default) =>
        _client.VerifyAsync(credential, documentSubject, nowEpochSeconds, cancellationToken);

    public void Dispose() => _client.Dispose();
}
