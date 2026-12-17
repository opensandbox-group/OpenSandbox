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

using System.Globalization;
using System.Security.Cryptography;
using System.Text.Json;
using System.Text.RegularExpressions;
using Microsoft.IdentityModel.JsonWebTokens;
using Microsoft.IdentityModel.Tokens;

namespace OpenSandbox.ResolverAuth;

/// <summary>Caller credential verification failure; map every <see cref="VerifyException"/> to HTTP 401.</summary>
public sealed class VerifyException : Exception
{
    public VerifyException(string code, string detail = "", Exception? innerException = null)
        : base(string.IsNullOrEmpty(detail) ? code : $"{code}: {detail}", innerException)
    {
        Code = code ?? throw new ArgumentNullException(nameof(code));
        Detail = detail ?? string.Empty;
    }

    public string Code { get; }
    public string Detail { get; }
}

public abstract class ParsedKid
{
    protected ParsedKid(string raw) => Raw = raw;
    public string Raw { get; }
}

public sealed class ParsedSidecarKid : ParsedKid
{
    public ParsedSidecarKid(string raw, string scope, string sandboxId, string incarnation)
        : base(raw)
    {
        Scope = scope;
        SandboxId = sandboxId;
        Incarnation = incarnation;
    }

    public string Scope { get; }
    public string SandboxId { get; }
    public string Incarnation { get; }
}

public sealed class ParsedPoolKid : ParsedKid
{
    public ParsedPoolKid(string raw, string pool, string version)
        : base(raw)
    {
        Pool = pool;
        Version = version;
    }

    public string Pool { get; }
    public string Version { get; }
}

public sealed class PrecheckResult
{
    public PrecheckResult(string alg, ParsedKid parsedKid)
    {
        Alg = alg;
        ParsedKid = parsedKid;
    }

    public string Alg { get; }
    public ParsedKid ParsedKid { get; }
}

public sealed class VerifierConfig
{
    private readonly HashSet<string>? _allowedPools;
    private readonly HashSet<string> _allowedAlgs;

    public VerifierConfig(
        string jwksBase,
        string expectedAudience = "",
        string expectedIssuer = ResolverAuthVerifier.DefaultIssuer,
        IEnumerable<string>? allowedPools = null,
        IEnumerable<string>? allowedAlgs = null)
    {
        JwksBase = jwksBase ?? throw new ArgumentNullException(nameof(jwksBase));
        ExpectedAudience = expectedAudience ?? string.Empty;
        ExpectedIssuer = string.IsNullOrEmpty(expectedIssuer) ? ResolverAuthVerifier.DefaultIssuer : expectedIssuer;

        var algSet = new HashSet<string>(allowedAlgs ?? ResolverAuthVerifier.DefaultAllowedAlgs, StringComparer.Ordinal);
        if (algSet.Count == 0 || !algSet.IsSubsetOf(ResolverAuthVerifier.SupportedAlgs))
        {
            throw new ArgumentException("allowedAlgs must be a non-empty subset of [ES512]", nameof(allowedAlgs));
        }

        _allowedAlgs = algSet;
        _allowedPools = allowedPools is null ? null : new HashSet<string>(allowedPools, StringComparer.Ordinal);
    }

    public string JwksBase { get; }
    public string ExpectedIssuer { get; }
    public string ExpectedAudience { get; }
    public IReadOnlyCollection<string>? AllowedPools => _allowedPools;
    public IReadOnlyCollection<string> AllowedAlgs => _allowedAlgs;

    internal bool IsAlgAllowed(string alg) => _allowedAlgs.Contains(alg);
    internal bool IsPoolAllowed(string pool) => _allowedPools is null || _allowedPools.Contains(pool);
}

/// <summary>
/// Offline ES512 verification of OpenSandbox egress caller credentials (OSEP-0025),
/// delegating JWS/JWT/JWK parsing and RFC 7518 132-byte P1363 verification to
/// <see cref="Microsoft.IdentityModel.JsonWebTokens.JsonWebTokenHandler"/>.
/// </summary>
public static class ResolverAuthVerifier
{
    public const string CredentialHeader = "OpenSandbox-Egress-Credential";
    public const string DefaultIssuer = "opensandbox";
    public const string Typ = "JWT";
    public const long LeewaySeconds = 30;
    public const long TtlMaxSeconds = 900;
    public const int MaxPoolNameLen = 253;

    public const string ErrAlgPinned = "alg_pinned";
    public const string ErrTypInvalid = "typ_invalid";
    public const string ErrKidMissing = "kid_missing";
    public const string ErrKidGrammar = "kid_grammar";
    public const string ErrHeaderParameter = "header_parameter";
    public const string ErrAudience = "audience";
    public const string ErrKidScopeMismatch = "kid_scope_mismatch";
    public const string ErrPoolNotAllowed = "pool_not_allowed";
    public const string ErrUnknownKid = "unknown_kid";
    public const string ErrIssuer = "issuer";
    public const string ErrSignature = "signature";
    public const string ErrWindow = "window";
    public const string ErrExpired = "expired";
    public const string ErrIatFuture = "iat_future";
    public const string ErrJtiMissing = "jti_missing";
    public const string ErrSubjectMismatch = "subject_mismatch";

    public static readonly IReadOnlyCollection<string> SupportedAlgs = Array.AsReadOnly(new[] { "ES512" });
    public static readonly IReadOnlyCollection<string> DefaultAllowedAlgs = Array.AsReadOnly(new[] { "ES512" });

    private static readonly HashSet<string> AllowedHeaderParams = new(StringComparer.Ordinal) { "alg", "kid", "typ" };
    private static readonly HashSet<string> LoopbackHosts = new(StringComparer.OrdinalIgnoreCase) { "localhost", "127.0.0.1", "::1" };
    private static readonly Regex SidecarKidRegex = new(@"\Asbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})\z", RegexOptions.Compiled | RegexOptions.CultureInvariant);
    private static readonly Regex PoolKidRegex = new(@"\Apool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)\z", RegexOptions.Compiled | RegexOptions.CultureInvariant);
    private static readonly JsonWebTokenHandler TokenHandler = new() { MapInboundClaims = false };

    public static ParsedKid? ParseKid(string? kid)
    {
        if (string.IsNullOrEmpty(kid))
        {
            return null;
        }

        var sidecar = SidecarKidRegex.Match(kid);
        if (sidecar.Success)
        {
            return new ParsedSidecarKid(kid!, sidecar.Groups[1].Value, sidecar.Groups[2].Value, sidecar.Groups[3].Value);
        }

        if (kid!.StartsWith("pool.", StringComparison.Ordinal))
        {
            var vIdx = kid.LastIndexOf(".v", StringComparison.Ordinal);
            if (vIdx <= 5 || vIdx - 5 > MaxPoolNameLen)
            {
                return null;
            }

            var poolMatch = PoolKidRegex.Match(kid);
            if (poolMatch.Success && poolMatch.Groups[1].Value.Length <= MaxPoolNameLen)
            {
                return new ParsedPoolKid(kid, poolMatch.Groups[1].Value, "v" + poolMatch.Groups[2].Value);
            }
        }

        return null;
    }

    public static bool IsValidKid(string? kid) => ParseKid(kid) is not null;

    public static string CanonicalResolverAudience(string endpoint)
    {
        if (endpoint is null)
        {
            throw new ArgumentNullException(nameof(endpoint));
        }

        var trimmed = endpoint.Trim();
        if (trimmed.IndexOf('?') >= 0 || trimmed.IndexOf('#') >= 0)
        {
            throw new ArgumentException("Resolver endpoint must not carry query or fragment", nameof(endpoint));
        }

        var schemeSep = trimmed.IndexOf("://", StringComparison.Ordinal);
        if (schemeSep <= 0)
        {
            throw new ArgumentException($"Unsupported resolver endpoint: {endpoint}", nameof(endpoint));
        }

        var scheme = trimmed.Substring(0, schemeSep).ToLowerInvariant();
        if (scheme != "https" && scheme != "http")
        {
            throw new ArgumentException($"Unsupported resolver endpoint scheme: {scheme}", nameof(endpoint));
        }

        var afterScheme = trimmed.Substring(schemeSep + 3);
        var slashIdx = afterScheme.IndexOf('/');
        var rawAuthority = slashIdx < 0 ? afterScheme : afterScheme.Substring(0, slashIdx);
        if (rawAuthority.IndexOf('@') >= 0)
        {
            throw new ArgumentException("Resolver endpoint must not carry userinfo", nameof(endpoint));
        }

        if (!Uri.TryCreate(trimmed, UriKind.Absolute, out var uri) ||
            !string.IsNullOrEmpty(uri.UserInfo) ||
            !string.IsNullOrEmpty(uri.Query) ||
            !string.IsNullOrEmpty(uri.Fragment))
        {
            throw new ArgumentException($"Invalid resolver endpoint: {endpoint}", nameof(endpoint));
        }

        var bareHost = uri.DnsSafeHost.ToLowerInvariant();
        if (string.IsNullOrEmpty(bareHost))
        {
            throw new ArgumentException($"Resolver endpoint missing host: {endpoint}", nameof(endpoint));
        }

        // Preserve the configured bracketed IPv6 literal spelling to match Go egress signing.
        var hostLiteral = bareHost;
        if (rawAuthority.StartsWith("[", StringComparison.Ordinal))
        {
            var closeBracket = rawAuthority.IndexOf(']');
            if (closeBracket > 1)
            {
                hostLiteral = rawAuthority.Substring(1, closeBracket - 1).ToLowerInvariant();
            }
        }

        if (scheme == "http" && !LoopbackHosts.Contains(hostLiteral))
        {
            throw new ArgumentException($"Plaintext http:// resolver endpoint must target loopback: {endpoint}", nameof(endpoint));
        }

        var port = uri.Port;
        var omitPort = port <= 0 || (scheme == "https" && port == 443) || (scheme == "http" && port == 80);
        var hostDisplay = hostLiteral.IndexOf(':') >= 0 ? $"[{hostLiteral}]" : hostLiteral;
        var authority = omitPort ? hostDisplay : $"{hostDisplay}:{port.ToString(CultureInfo.InvariantCulture)}";
        // Uri.AbsolutePath percent-encodes non-ASCII UTF-8 bytes per RFC 3986.
        var encodedPath = uri.AbsolutePath.TrimEnd('/');
        return $"credential-resolver@{scheme}://{authority}{encodedPath}";
    }

    public static PrecheckResult PrecheckCredentialHeader(string credential, string documentSubject, VerifierConfig config)
    {
        if (config is null)
        {
            throw new ArgumentNullException(nameof(config));
        }

        if (string.IsNullOrEmpty(credential))
        {
            throw new VerifyException(ErrSignature, "credential is empty");
        }

        JsonWebToken jwt;
        try
        {
            jwt = new JsonWebToken(credential);
        }
        catch (Exception ex)
        {
            throw new VerifyException(ErrSignature, "credential is not a valid compact JWS", ex);
        }

        if (string.IsNullOrEmpty(jwt.Alg) || !config.IsAlgAllowed(jwt.Alg))
        {
            throw new VerifyException(ErrAlgPinned, $"alg '{jwt.Alg}' is not allowed");
        }

        using var headerDoc = JsonDocument.Parse(Base64UrlEncoder.DecodeBytes(jwt.EncodedHeader));
        var header = headerDoc.RootElement;
        if (header.TryGetProperty("typ", out var typEl) && typEl.ValueKind != JsonValueKind.Null &&
            (typEl.ValueKind != JsonValueKind.String || typEl.GetString() != Typ))
        {
            throw new VerifyException(ErrTypInvalid, $"typ is not {Typ}");
        }

        if (string.IsNullOrEmpty(jwt.Kid))
        {
            throw new VerifyException(ErrKidMissing, "header carries no kid");
        }

        var parsedKid = ParseKid(jwt.Kid)
            ?? throw new VerifyException(ErrKidGrammar, "kid does not match the platform identifier grammar");

        foreach (var prop in header.EnumerateObject())
        {
            if (!AllowedHeaderParams.Contains(prop.Name))
            {
                throw new VerifyException(ErrHeaderParameter, $"unexpected header parameter: {prop.Name}");
            }
        }

        if (string.IsNullOrEmpty(config.ExpectedAudience))
        {
            throw new VerifyException(ErrAudience, "expectedAudience is not configured");
        }

        AssertKidScope(parsedKid, documentSubject, config);
        return new PrecheckResult(jwt.Alg, parsedKid);
    }

    private static void AssertKidScope(ParsedKid parsedKid, string subject, VerifierConfig config)
    {
        if (parsedKid is ParsedSidecarKid sbx && sbx.SandboxId != subject)
        {
            throw new VerifyException(ErrKidScopeMismatch, $"sidecar kid sandboxId '{sbx.SandboxId}' != subject '{subject}'");
        }

        if (parsedKid is ParsedPoolKid pool && !config.IsPoolAllowed(pool.Pool))
        {
            throw new VerifyException(ErrPoolNotAllowed, $"pool '{pool.Pool}' is not in allowedPools");
        }
    }

    internal static void ValidatePublicECP521Coordinates(JsonWebKey jwk)
    {
        if (string.IsNullOrEmpty(jwk.X) || string.IsNullOrEmpty(jwk.Y))
        {
            throw new ArgumentException("EC P-521 JWK missing x or y coordinate");
        }

        var x = Base64UrlEncoder.DecodeBytes(jwk.X);
        var y = Base64UrlEncoder.DecodeBytes(jwk.Y);
        // RFC 7518 Section 6.2.1: P-521 coordinates are fixed 66 bytes (ceil(521/8)).
        if (x.Length != 66 || y.Length != 66)
        {
            throw new ArgumentException("EC P-521 JWK coordinates must each be 66 bytes");
        }

        var ecParams = new ECParameters
        {
            Curve = ECCurve.NamedCurves.nistP521,
            Q = new ECPoint { X = x, Y = y },
        };
        using var ecdsa = ECDsa.Create();
        ecdsa.ImportParameters(ecParams);
    }

    internal static JsonWebKey LoadPublicECP521Jwk(string jwkJson, string expectedKid, string expectedAlg)
    {
        try
        {
            using var doc = JsonDocument.Parse(jwkJson);
            var root = doc.RootElement;
            if (root.ValueKind != JsonValueKind.Object || root.TryGetProperty("d", out _))
            {
                throw new VerifyException(ErrUnknownKid, "public JWK must not carry private coordinate d");
            }

            var jwk = new JsonWebKey(jwkJson);
            if (jwk.HasPrivateKey || jwk.Kty != "EC" || jwk.Crv != "P-521" || jwk.Use != "sig" ||
                jwk.Alg != expectedAlg || jwk.Kid != expectedKid)
            {
                throw new VerifyException(ErrUnknownKid, "JWK does not match public EC/P-521/sig and header alg/kid");
            }

            ValidatePublicECP521Coordinates(jwk);
            return jwk;
        }
        catch (VerifyException)
        {
            throw;
        }
        catch (Exception ex)
        {
            throw new VerifyException(ErrUnknownKid, "JWK is not a valid EC P-521 public key", ex);
        }
    }

    public static Task<string> VerifyCredentialAsync(
        string credential,
        string? jwkJson,
        string documentSubject,
        VerifierConfig config,
        long nowEpochSeconds)
    {
        var precheck = PrecheckCredentialHeader(credential, documentSubject, config);
        if (string.IsNullOrWhiteSpace(jwkJson))
        {
            throw new VerifyException(ErrUnknownKid, $"kid '{precheck.ParsedKid.Raw}' absent from JWKS");
        }

        var jwk = LoadPublicECP521Jwk(jwkJson!, precheck.ParsedKid.Raw, precheck.Alg);
        return VerifyPrecheckedCredentialAsync(precheck, credential, jwk, documentSubject, config, nowEpochSeconds);
    }

    internal static async Task<string> VerifyPrecheckedCredentialAsync(
        PrecheckResult precheck,
        string credential,
        JsonWebKey? jwk,
        string documentSubject,
        VerifierConfig config,
        long nowEpochSeconds)
    {
        if (jwk is null)
        {
            throw new VerifyException(ErrUnknownKid, $"kid '{precheck.ParsedKid.Raw}' absent from JWKS");
        }

        if (jwk.HasPrivateKey || jwk.Kty != "EC" || jwk.Crv != "P-521" || jwk.Use != "sig" ||
            jwk.Alg != precheck.Alg || jwk.Kid != precheck.ParsedKid.Raw)
        {
            throw new VerifyException(ErrUnknownKid, "JWK does not match public EC/P-521/sig and header alg/kid");
        }

        var validationParameters = new TokenValidationParameters
        {
            ValidateIssuerSigningKey = true,
            IssuerSigningKey = jwk,
            ValidAlgorithms = config.AllowedAlgs,
            ValidateIssuer = true,
            ValidIssuer = config.ExpectedIssuer,
            ValidateAudience = false,
            ValidateLifetime = false,
            RequireSignedTokens = true,
            RequireExpirationTime = false,
        };

        var result = await TokenHandler.ValidateTokenAsync(credential, validationParameters).ConfigureAwait(false);
        if (!result.IsValid)
        {
            if (result.Exception is SecurityTokenInvalidIssuerException)
            {
                throw new VerifyException(ErrIssuer, result.Exception.Message, result.Exception);
            }

            throw new VerifyException(ErrSignature, result.Exception?.Message ?? "signature verification failed", result.Exception);
        }

        var jwt = (JsonWebToken)result.SecurityToken;
        using var payloadDoc = JsonDocument.Parse(Base64UrlEncoder.DecodeBytes(jwt.EncodedPayload));
        var claims = payloadDoc.RootElement;

        // OSEP-0025 requires aud to be an exact single JSON string (not an array).
        if (!claims.TryGetProperty("aud", out var audEl) || audEl.ValueKind != JsonValueKind.String || audEl.GetString() != config.ExpectedAudience)
        {
            throw new VerifyException(ErrAudience, "aud must match expectedAudience exactly");
        }

        if (!TryStrictInt64(claims, "iat", out var iat) || !TryStrictInt64(claims, "exp", out var exp) ||
            exp <= iat || unchecked((ulong)exp - (ulong)iat) > (ulong)TtlMaxSeconds)
        {
            throw new VerifyException(ErrWindow, $"iat/exp must be integer seconds with exp-iat in (0, {TtlMaxSeconds}]");
        }

        if (exp <= long.MaxValue - LeewaySeconds && nowEpochSeconds > exp + LeewaySeconds)
        {
            throw new VerifyException(ErrExpired, "credential expired");
        }

        if (nowEpochSeconds <= long.MaxValue - LeewaySeconds && iat > nowEpochSeconds + LeewaySeconds)
        {
            throw new VerifyException(ErrIatFuture, "iat is too far in the future");
        }

        if (!claims.TryGetProperty("jti", out var jtiEl) || jtiEl.ValueKind != JsonValueKind.String || string.IsNullOrEmpty(jtiEl.GetString()))
        {
            throw new VerifyException(ErrJtiMissing, "jti claim must be a non-empty string");
        }

        if (!claims.TryGetProperty("sub", out var subEl) || subEl.ValueKind != JsonValueKind.String)
        {
            throw new VerifyException(ErrSubjectMismatch, "JWT sub does not equal the resolve document subject");
        }
        var subject = subEl.GetString();
        if (string.IsNullOrEmpty(subject) || subject != documentSubject)
        {
            throw new VerifyException(ErrSubjectMismatch, "JWT sub does not equal the resolve document subject");
        }

        AssertKidScope(precheck.ParsedKid, subject!, config);
        return subject!;
    }

    private static bool TryStrictInt64(JsonElement obj, string name, out long value)
    {
        value = 0;
        if (!obj.TryGetProperty(name, out var prop) || prop.ValueKind != JsonValueKind.Number)
        {
            return false;
        }

        var raw = prop.GetRawText();
        return raw.IndexOf('.') < 0 && raw.IndexOf('e') < 0 && raw.IndexOf('E') < 0 && prop.TryGetInt64(out value);
    }
}
