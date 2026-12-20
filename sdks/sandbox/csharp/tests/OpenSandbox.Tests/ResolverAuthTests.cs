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

using System.Net;
using System.Net.Security;
using System.Net.Sockets;
using System.Security.Authentication;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Text.Json;
using FluentAssertions;
using Microsoft.IdentityModel.Tokens;
using OpenSandbox.ResolverAuth;
using Xunit;

namespace OpenSandbox.Tests;

public sealed class ResolverAuthTests
{
    private static string FindVectorsPath()
    {
        for (var dir = new DirectoryInfo(AppContext.BaseDirectory); dir is not null; dir = dir.Parent)
        {
            var candidate = Path.Combine(dir.FullName, "components", "egress", "pkg", "credentialvault", "testdata", "resolver_auth_vectors.json");
            if (File.Exists(candidate))
            {
                return candidate;
            }
        }

        throw new FileNotFoundException("Could not locate resolver_auth_vectors.json");
    }

    private static string ExportPublicJwkJson(ECDsa key, string kid)
    {
        var p = key.ExportParameters(includePrivateParameters: false);
        return JsonSerializer.Serialize(new Dictionary<string, string>
        {
            ["kty"] = "EC", ["crv"] = "P-521",
            ["x"] = Base64UrlEncoder.Encode(p.Q.X!), ["y"] = Base64UrlEncoder.Encode(p.Q.Y!),
            ["kid"] = kid, ["alg"] = "ES512", ["use"] = "sig",
        });
    }

    private static string MintEs512(ECDsa key, string kid, string aud, long ts)
    {
        var hB64 = Base64UrlEncoder.Encode(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(new { alg = "ES512", typ = "JWT", kid })));
        var pB64 = Base64UrlEncoder.Encode(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(new
        {
            iss = ResolverAuthVerifier.DefaultIssuer, aud, sub = "sbx-1", iat = ts - 10, exp = ts + 890, jti = "n1",
        })));
        var sig = key.SignData(Encoding.ASCII.GetBytes($"{hB64}.{pB64}"), HashAlgorithmName.SHA512, DSASignatureFormat.IeeeP1363FixedFieldConcatenation);
        return $"{hB64}.{pB64}.{Base64UrlEncoder.Encode(sig)}";
    }

    [Fact]
    public async Task SharedCrossLanguageVectors_AndPrecheckZeroHttp()
    {
        using var doc = JsonDocument.Parse(await File.ReadAllTextAsync(FindVectorsPath(), Encoding.UTF8));
        var root = doc.RootElement;
        var c = root.GetProperty("contract");
        ResolverAuthVerifier.CredentialHeader.Should().Be(c.GetProperty("header").GetString());
        ResolverAuthVerifier.DefaultIssuer.Should().Be(c.GetProperty("issuer").GetString());
        ResolverAuthVerifier.TtlMaxSeconds.Should().Be(c.GetProperty("ttl_max_seconds").GetInt64());
        ResolverAuthVerifier.LeewaySeconds.Should().Be(c.GetProperty("leeway_seconds").GetInt64());
        ResolverAuthVerifier.MaxPoolNameLen.Should().Be(c.GetProperty("max_pool_name_length").GetInt32());
        JwksClient.DefaultMaxCacheAge.Should().Be(TimeSpan.FromSeconds(900));

        foreach (var tc in root.GetProperty("audience_cases").EnumerateArray())
        {
            ResolverAuthVerifier.CanonicalResolverAudience(tc.GetProperty("endpoint").GetString()!)
                .Should().Be(tc.GetProperty("expected").GetString());
        }

        foreach (var bad in root.GetProperty("invalid_audience_cases").EnumerateArray())
        {
            FluentActions.Invoking(() => ResolverAuthVerifier.CanonicalResolverAudience(bad.GetString()!))
                .Should().Throw<ArgumentException>();
        }

        var kidCases = root.GetProperty("kid_cases");
        foreach (var k in kidCases.GetProperty("valid").EnumerateArray())
        {
            ResolverAuthVerifier.IsValidKid(k.GetString()).Should().BeTrue();
        }

        foreach (var k in kidCases.GetProperty("invalid").EnumerateArray())
        {
            ResolverAuthVerifier.IsValidKid(k.GetString()).Should().BeFalse();
        }

        var keys = root.GetProperty("keys").EnumerateObject().ToDictionary(p => p.Name, p => p.Value.GetRawText(), StringComparer.Ordinal);
        foreach (var pv in root.GetProperty("positive_vectors").EnumerateArray())
        {
            var pools = pv.TryGetProperty("allowed_pools", out var ap) ? ap.EnumerateArray().Select(e => e.GetString()!).ToArray() : null;
            var cfg = new VerifierConfig("https://s/v1/credential-vault", pv.GetProperty("expected_aud").GetString()!, pv.GetProperty("expected_issuer").GetString()!, pools);
            var sub = await ResolverAuthVerifier.VerifyCredentialAsync(
                pv.GetProperty("credential").GetString()!, keys[pv.GetProperty("kid").GetString()!], pv.GetProperty("document_subject").GetString()!, cfg, pv.GetProperty("now").GetInt64());
            sub.Should().Be(pv.GetProperty("document_subject").GetString(), pv.GetProperty("name").GetString());
        }

        foreach (var nv in root.GetProperty("negative_vectors").EnumerateArray())
        {
            var name = nv.GetProperty("name").GetString()!;
            var pools = nv.TryGetProperty("allowed_pools", out var ap) ? ap.EnumerateArray().Select(e => e.GetString()!).ToArray() : null;
            var cfg = new VerifierConfig("https://s/v1/credential-vault", nv.GetProperty("expected_aud").GetString()!, nv.GetProperty("expected_issuer").GetString()!, pools);
            string? jwk = nv.TryGetProperty("override_jwk", out var ov) ? ov.GetRawText()
                : nv.TryGetProperty("kid", out var ke) && keys.TryGetValue(ke.GetString()!, out var k) ? k : null;
            var want = nv.GetProperty("expected_error").GetString()!;

            (await FluentActions.Awaiting(() => ResolverAuthVerifier.VerifyCredentialAsync(
                    nv.GetProperty("credential").GetString()!, jwk, nv.GetProperty("document_subject").GetString()!, cfg, nv.GetProperty("now").GetInt64()))
                .Should().ThrowAsync<VerifyException>(name)).Which.Code.Should().Be(want, name);

            if (nv.TryGetProperty("precheck", out var pc) && pc.GetBoolean())
            {
                using var auth = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
                {
                    JwksBase = cfg.JwksBase, ExpectedIssuer = cfg.ExpectedIssuer, ExpectedAudience = cfg.ExpectedAudience, AllowedPools = cfg.AllowedPools,
                    Transport = (_, _, _) => throw new InvalidOperationException($"precheck {name} triggered HTTP"),
                });
                (await FluentActions.Awaiting(() => auth.VerifyCallerAsync(
                        nv.GetProperty("credential").GetString()!, nv.GetProperty("document_subject").GetString()!, nv.GetProperty("now").GetInt64()))
                    .Should().ThrowAsync<VerifyException>(name)).Which.Code.Should().Be(want, name);
            }
        }
    }

    [Fact]
    public async Task JwksClient_LifecycleRefresh404_503SingleflightAndConcurrencyCap()
    {
        using var key = ECDsa.Create(ECCurve.NamedCurves.nistP521);
        const string kid = "sbx.default.sbx-1.a1b2c3d4e5f6";
        var aud = ResolverAuthVerifier.CanonicalResolverAudience("https://resolver.internal:443/");
        long nowSec = 1790000100;
        var mode = "ok";

        using (var auth = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
        {
            JwksBase = "https://server.internal/v1/credential-vault",
            ExpectedAudience = aud,
            Now = () => DateTimeOffset.FromUnixTimeSeconds(Interlocked.Read(ref nowSec)),
            Transport = (_, _, _) => Task.FromResult(mode switch
            {
                "ok" => new JwksTransportResponse(200, Encoding.UTF8.GetBytes($"{{\"keys\":[{ExportPublicJwkJson(key, kid)}]}}")),
                "404" => new JwksTransportResponse(404, Encoding.UTF8.GetBytes("{}")),
                _ => new JwksTransportResponse(503, Encoding.UTF8.GetBytes("{}")),
            }),
        }))
        {
            (await auth.VerifyCallerAsync(MintEs512(key, kid, aud, nowSec), "sbx-1")).Should().Be("sbx-1");
            auth.JwksFetchCount.Should().Be(1);

            mode = "503";
            Interlocked.Add(ref nowSec, 899);
            (await auth.VerifyCallerAsync(MintEs512(key, kid, aud, nowSec), "sbx-1")).Should().Be("sbx-1");
            auth.JwksFetchCount.Should().Be(1);

            Interlocked.Add(ref nowSec, 2);
            (await FluentActions.Awaiting(() => auth.VerifyCallerAsync(MintEs512(key, kid, aud, nowSec), "sbx-1"))
                .Should().ThrowAsync<VerifyException>()).Which.Code.Should().Be(ResolverAuthVerifier.ErrUnknownKid);
            mode = "ok";
            (await auth.VerifyCallerAsync(MintEs512(key, kid, aud, nowSec), "sbx-1")).Should().Be("sbx-1");
            auth.JwksFetchCount.Should().Be(3);

            mode = "404";
            Interlocked.Add(ref nowSec, 901);
            await FluentActions.Awaiting(() => auth.VerifyCallerAsync(MintEs512(key, kid, aud, nowSec), "sbx-1")).Should().ThrowAsync<VerifyException>();
            await FluentActions.Awaiting(() => auth.VerifyCallerAsync(MintEs512(key, kid, aud, nowSec), "sbx-1")).Should().ThrowAsync<VerifyException>();
            auth.JwksFetchCount.Should().Be(4);
        }

        // Singleflight + concurrency cap.
        int active = 0, maxObserved = 0;
        var gate = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        using var conc = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
        {
            JwksBase = "https://server.internal/v1/credential-vault", ExpectedAudience = aud, MaxConcurrentFetches = 2,
            Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec),
            Transport = async (url, _, _) =>
            {
                var cur = Interlocked.Increment(ref active);
                for (var prev = Volatile.Read(ref maxObserved); cur > prev && Interlocked.CompareExchange(ref maxObserved, cur, prev) != prev; prev = Volatile.Read(ref maxObserved))
                {
                }

                await gate.Task.ConfigureAwait(false);
                Interlocked.Decrement(ref active);
                var k = url[(url.LastIndexOf('/') + 1)..];
                return new JwksTransportResponse(200, Encoding.UTF8.GetBytes($"{{\"keys\":[{ExportPublicJwkJson(key, k)}]}}"));
            },
        });
        var kids = new[] { "pool.p1.v1", "pool.p1.v1", "pool.p1.v1", "pool.p2.v1", "pool.p3.v1" };
        var tasks = kids.Select(k => conc.VerifyCallerAsync(MintEs512(key, k, aud, nowSec), "sbx-1")).ToArray();
        await Task.Delay(50);
        gate.SetResult(true);
        (await Task.WhenAll(tasks)).Should().OnlyContain(s => s == "sbx-1");
        maxObserved.Should().BeLessThanOrEqualTo(2);
        conc.JwksFetchCount.Should().Be(3);
    }

    [Fact]
    public async Task JwksClient_RealHttpsWithCaPinningAndNoRedirects()
    {
        FluentActions.Invoking(() => new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
        {
            JwksBase = "http://server.internal/v1/credential-vault", ExpectedAudience = "credential-resolver@https://resolver.internal",
        })).Should().Throw<ArgumentException>();

        using var tlsKey = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        var req = new CertificateRequest("CN=localhost", tlsKey, HashAlgorithmName.SHA256);
        req.CertificateExtensions.Add(new X509BasicConstraintsExtension(true, false, 0, true));
        var san = new SubjectAlternativeNameBuilder();
        san.AddDnsName("localhost");
        san.AddIpAddress(IPAddress.Loopback);
        req.CertificateExtensions.Add(san.Build());
        using var cert = req.CreateSelfSigned(DateTimeOffset.UtcNow.AddMinutes(-5), DateTimeOffset.UtcNow.AddDays(1));

        using var signingKey = ECDsa.Create(ECCurve.NamedCurves.nistP521);
        const string kid = "pool.team.a.v1";
        var jwksBody = $"{{\"keys\":[{ExportPublicJwkJson(signingKey, kid)}]}}";
        var aud = ResolverAuthVerifier.CanonicalResolverAudience("https://resolver.internal");
        const long nowSec = 1790000100;

        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        using var stopCts = new CancellationTokenSource();
        var serverTask = Task.Run(async () =>
        {
            while (!stopCts.IsCancellationRequested)
            {
                TcpClient client;
                try { client = await listener.AcceptTcpClientAsync(stopCts.Token); }
                catch { break; }

                _ = Task.Run(async () =>
                {
                    using (client)
                    using (var ssl = new SslStream(client.GetStream(), false))
                    {
                        try
                        {
                            await ssl.AuthenticateAsServerAsync(cert, false, SslProtocols.Tls12 | SslProtocols.Tls13, false);
                            using var reader = new StreamReader(ssl, Encoding.ASCII, leaveOpen: true);
                            var line = await reader.ReadLineAsync();
                            if (string.IsNullOrEmpty(line)) return;
                            while (!string.IsNullOrEmpty(await reader.ReadLineAsync())) { }
                            var path = line.Split(' ')[1];
                            var raw = path == $"/v1/credential-vault/jwks/{kid}"
                                ? $"HTTP/1.1 200 OK\r\nContent-Length: {Encoding.UTF8.GetByteCount(jwksBody)}\r\nConnection: close\r\n\r\n{jwksBody}"
                                : path == "/v1/credential-vault/jwks/pool.redir.v1"
                                    ? $"HTTP/1.1 302 Found\r\nLocation: /v1/credential-vault/jwks/{kid}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                                    : "HTTP/1.1 404 Not Found\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}";
                            await ssl.WriteAsync(Encoding.UTF8.GetBytes(raw));
                            await ssl.FlushAsync();
                        }
                        catch { }
                    }
                });
            }
        });

        try
        {
            var baseUrl = $"https://127.0.0.1:{((IPEndPoint)listener.LocalEndpoint).Port}/v1/credential-vault";
            var tok = MintEs512(signingKey, kid, aud, nowSec);

            using (var untrusted = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions { JwksBase = baseUrl, ExpectedAudience = aud, Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec) }))
            {
                await FluentActions.Awaiting(() => untrusted.VerifyCallerAsync(tok, "sbx-1")).Should().ThrowAsync<VerifyException>();
            }

            using (var pinned = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions { JwksBase = baseUrl, ExpectedAudience = aud, CaCertPem = cert.ExportCertificatePem(), Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec) }))
            {
                (await pinned.VerifyCallerAsync(tok, "sbx-1")).Should().Be("sbx-1");
                await FluentActions.Awaiting(() => pinned.VerifyCallerAsync(MintEs512(signingKey, "pool.redir.v1", aud, nowSec), "sbx-1")).Should().ThrowAsync<VerifyException>();
            }
        }
        finally
        {
            stopCts.Cancel();
            listener.Stop();
            await serverTask;
        }
    }

    [Fact]
    public async Task JwksClient_TwoTierPkiRootPinningAndCorruptJwkRejectedAsUnknownKid()
    {
        using var signingKey = ECDsa.Create(ECCurve.NamedCurves.nistP521);
        const string kid = "pool.team.a.v1";
        var aud = ResolverAuthVerifier.CanonicalResolverAudience("https://resolver.internal");
        const long nowSec = 1790000100;
        var tok = MintEs512(signingKey, kid, aud, nowSec);

        // Corrupt P-521 coordinates must fail as unknown_kid (not signature) and must not be positively cached.
        var badJwk = JsonSerializer.Serialize(new Dictionary<string, string>
        {
            ["kty"] = "EC", ["crv"] = "P-521",
            ["x"] = Base64UrlEncoder.Encode(new byte[66]),
            ["y"] = Base64UrlEncoder.Encode(new byte[66]),
            ["kid"] = kid, ["alg"] = "ES512", ["use"] = "sig",
        });
        var cfg = new VerifierConfig("https://server.internal/v1/credential-vault", aud);
        (await FluentActions.Awaiting(() => ResolverAuthVerifier.VerifyCredentialAsync(tok, badJwk, "sbx-1", cfg, nowSec))
            .Should().ThrowAsync<VerifyException>()).Which.Code.Should().Be(ResolverAuthVerifier.ErrUnknownKid);

        using (var corruptAuth = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
        {
            JwksBase = "https://server.internal/v1/credential-vault",
            ExpectedAudience = aud,
            Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec),
            Transport = (_, _, _) => Task.FromResult(new JwksTransportResponse(200, Encoding.UTF8.GetBytes($"{{\"keys\":[{badJwk}]}}"))),
        }))
        {
            (await FluentActions.Awaiting(() => corruptAuth.VerifyCallerAsync(tok, "sbx-1"))
                .Should().ThrowAsync<VerifyException>()).Which.Code.Should().Be(ResolverAuthVerifier.ErrUnknownKid);
            (await FluentActions.Awaiting(() => corruptAuth.VerifyCallerAsync(tok, "sbx-1"))
                .Should().ThrowAsync<VerifyException>()).Which.Code.Should().Be(ResolverAuthVerifier.ErrUnknownKid);
            corruptAuth.JwksFetchCount.Should().Be(2);
        }

        // Standard 2-tier PKI: Root CA -> Intermediate CA -> Leaf; pin Root CA only.
        var now = DateTimeOffset.UtcNow;
        using var rootKey = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        var rootReq = new CertificateRequest("CN=Test Root CA", rootKey, HashAlgorithmName.SHA256);
        rootReq.CertificateExtensions.Add(new X509BasicConstraintsExtension(true, false, 0, true));
        rootReq.CertificateExtensions.Add(new X509KeyUsageExtension(X509KeyUsageFlags.KeyCertSign | X509KeyUsageFlags.CrlSign, true));
        rootReq.CertificateExtensions.Add(new X509SubjectKeyIdentifierExtension(rootReq.PublicKey, false));
        using var rootCert = rootReq.CreateSelfSigned(now.AddMinutes(-5), now.AddDays(1));

        using var interKey = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        var interReq = new CertificateRequest("CN=Test Intermediate CA", interKey, HashAlgorithmName.SHA256);
        interReq.CertificateExtensions.Add(new X509BasicConstraintsExtension(true, true, 0, true));
        interReq.CertificateExtensions.Add(new X509KeyUsageExtension(X509KeyUsageFlags.KeyCertSign | X509KeyUsageFlags.CrlSign, true));
        interReq.CertificateExtensions.Add(new X509SubjectKeyIdentifierExtension(interReq.PublicKey, false));
        using var interPub = interReq.Create(rootCert, now.AddMinutes(-5), now.AddDays(1), new byte[] { 1, 2, 3, 4 });
        using var interCert = interPub.CopyWithPrivateKey(interKey);

        using var leafKey = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        var leafReq = new CertificateRequest("CN=localhost", leafKey, HashAlgorithmName.SHA256);
        leafReq.CertificateExtensions.Add(new X509BasicConstraintsExtension(false, false, 0, true));
        var san = new SubjectAlternativeNameBuilder();
        san.AddDnsName("localhost");
        san.AddIpAddress(IPAddress.Loopback);
        leafReq.CertificateExtensions.Add(san.Build());
        using var leafPub = leafReq.Create(interCert, now.AddMinutes(-5), now.AddDays(1), new byte[] { 5, 6, 7, 8 });
        using var leafCert = leafPub.CopyWithPrivateKey(leafKey);

        var serverCtx = SslStreamCertificateContext.Create(leafCert, new X509Certificate2Collection { interPub });
        var jwksBody = $"{{\"keys\":[{ExportPublicJwkJson(signingKey, kid)}]}}";

        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        using var stopCts = new CancellationTokenSource();
        var serverTask = Task.Run(async () =>
        {
            while (!stopCts.IsCancellationRequested)
            {
                TcpClient client;
                try { client = await listener.AcceptTcpClientAsync(stopCts.Token); }
                catch { break; }

                _ = Task.Run(async () =>
                {
                    using (client)
                    using (var ssl = new SslStream(client.GetStream(), false))
                    {
                        try
                        {
                            await ssl.AuthenticateAsServerAsync(new SslServerAuthenticationOptions
                            {
                                ServerCertificateContext = serverCtx,
                                ClientCertificateRequired = false,
                                EnabledSslProtocols = SslProtocols.Tls12 | SslProtocols.Tls13,
                            });
                            using var reader = new StreamReader(ssl, Encoding.ASCII, leaveOpen: true);
                            var line = await reader.ReadLineAsync();
                            if (string.IsNullOrEmpty(line)) return;
                            while (!string.IsNullOrEmpty(await reader.ReadLineAsync())) { }
                            var raw = $"HTTP/1.1 200 OK\r\nContent-Length: {Encoding.UTF8.GetByteCount(jwksBody)}\r\nConnection: close\r\n\r\n{jwksBody}";
                            await ssl.WriteAsync(Encoding.UTF8.GetBytes(raw));
                            await ssl.FlushAsync();
                        }
                        catch { }
                    }
                });
            }
        });

        try
        {
            var baseUrl = $"https://127.0.0.1:{((IPEndPoint)listener.LocalEndpoint).Port}/v1/credential-vault";
            using var pinned = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
            {
                JwksBase = baseUrl,
                ExpectedAudience = aud,
                CaCertPem = rootCert.ExportCertificatePem(),
                Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec),
            });
            (await pinned.VerifyCallerAsync(tok, "sbx-1")).Should().Be("sbx-1");
        }
        finally
        {
            stopCts.Cancel();
            listener.Stop();
            await serverTask;
        }

        // A certificate signed by the pinned Root CA with clientAuth-only EKU must be rejected.
        using var clientOnlyKey = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        var clientOnlyReq = new CertificateRequest("CN=localhost", clientOnlyKey, HashAlgorithmName.SHA256);
        clientOnlyReq.CertificateExtensions.Add(new X509BasicConstraintsExtension(false, false, 0, true));
        clientOnlyReq.CertificateExtensions.Add(new X509EnhancedKeyUsageExtension(new OidCollection { new("1.3.6.1.5.5.7.3.2") }, true));
        clientOnlyReq.CertificateExtensions.Add(san.Build());
        using var clientOnlyPub = clientOnlyReq.Create(rootCert, now.AddMinutes(-5), now.AddDays(1), new byte[] { 9, 10, 11, 12 });
        using var clientOnlyCert = clientOnlyPub.CopyWithPrivateKey(clientOnlyKey);

        using var clientOnlyListener = new TcpListener(IPAddress.Loopback, 0);
        clientOnlyListener.Start();
        using var clientOnlyCts = new CancellationTokenSource();
        var clientOnlyTask = Task.Run(async () =>
        {
            while (!clientOnlyCts.IsCancellationRequested)
            {
                TcpClient client;
                try { client = await clientOnlyListener.AcceptTcpClientAsync(clientOnlyCts.Token); }
                catch { break; }

                _ = Task.Run(async () =>
                {
                    using (client)
                    using (var ssl = new SslStream(client.GetStream(), false))
                    {
                        try
                        {
                            await ssl.AuthenticateAsServerAsync(clientOnlyCert, false, SslProtocols.Tls12 | SslProtocols.Tls13, false);
                            var raw = $"HTTP/1.1 200 OK\r\nContent-Length: {Encoding.UTF8.GetByteCount(jwksBody)}\r\nConnection: close\r\n\r\n{jwksBody}";
                            await ssl.WriteAsync(Encoding.UTF8.GetBytes(raw));
                            await ssl.FlushAsync();
                        }
                        catch { }
                    }
                });
            }
        });

        try
        {
            var baseUrl = $"https://127.0.0.1:{((IPEndPoint)clientOnlyListener.LocalEndpoint).Port}/v1/credential-vault";
            using var pinned = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
            {
                JwksBase = baseUrl,
                ExpectedAudience = aud,
                CaCertPem = rootCert.ExportCertificatePem(),
                Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec),
            });
            await FluentActions.Awaiting(() => pinned.VerifyCallerAsync(tok, "sbx-1"))
                .Should().ThrowAsync<VerifyException>();
        }
        finally
        {
            clientOnlyCts.Cancel();
            clientOnlyListener.Stop();
            await clientOnlyTask;
        }
    }

    [Fact]
    public async Task VerifyCredentialAsync_RejectsInt64OverflowAndNonStringJtiOrSub()
    {
        using var key = ECDsa.Create(ECCurve.NamedCurves.nistP521);
        const string kid = "sbx.default.sbx-1.a1b2c3d4e5f6";
        var aud = ResolverAuthVerifier.CanonicalResolverAudience("https://resolver.internal:443/");
        var jwkJson = ExportPublicJwkJson(key, kid);
        var cfg = new VerifierConfig("https://server.internal/v1/credential-vault", aud);

        string SignClaims(object claimsObj)
        {
            var hB64 = Base64UrlEncoder.Encode(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(new { alg = "ES512", typ = "JWT", kid })));
            var pB64 = Base64UrlEncoder.Encode(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(claimsObj)));
            var sig = key.SignData(Encoding.ASCII.GetBytes($"{hB64}.{pB64}"), HashAlgorithmName.SHA512, DSASignatureFormat.IeeeP1363FixedFieldConcatenation);
            return $"{hB64}.{pB64}.{Base64UrlEncoder.Encode(sig)}";
        }

        var overflowWindowToken = SignClaims(new
        {
            iss = ResolverAuthVerifier.DefaultIssuer,
            aud,
            sub = "sbx-1",
            iat = -10L,
            exp = long.MaxValue,
            jti = "n1",
        });
        (await FluentActions.Awaiting(() => ResolverAuthVerifier.VerifyCredentialAsync(overflowWindowToken, jwkJson, "sbx-1", cfg, 100))
            .Should().ThrowAsync<VerifyException>()).Which.Code.Should().Be(ResolverAuthVerifier.ErrWindow);

        var numericJtiToken = SignClaims(new
        {
            iss = ResolverAuthVerifier.DefaultIssuer,
            aud,
            sub = "sbx-1",
            iat = 90L,
            exp = 200L,
            jti = 12345,
        });
        (await FluentActions.Awaiting(() => ResolverAuthVerifier.VerifyCredentialAsync(numericJtiToken, jwkJson, "sbx-1", cfg, 100))
            .Should().ThrowAsync<VerifyException>()).Which.Code.Should().BeOneOf(ResolverAuthVerifier.ErrJtiMissing, ResolverAuthVerifier.ErrSignature);

        const string poolKid = "pool.my-pool.v1";
        var poolJwkJson = ExportPublicJwkJson(key, poolKid);
        var poolHeaderB64 = Base64UrlEncoder.Encode(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(new { alg = "ES512", typ = "JWT", kid = poolKid })));
        var poolPayloadB64 = Base64UrlEncoder.Encode(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(new
        {
            iss = ResolverAuthVerifier.DefaultIssuer,
            aud,
            sub = 123,
            iat = 90L,
            exp = 200L,
            jti = "n1",
        })));
        var poolSig = key.SignData(Encoding.ASCII.GetBytes($"{poolHeaderB64}.{poolPayloadB64}"), HashAlgorithmName.SHA512, DSASignatureFormat.IeeeP1363FixedFieldConcatenation);
        var numericSubToken = $"{poolHeaderB64}.{poolPayloadB64}.{Base64UrlEncoder.Encode(poolSig)}";
        (await FluentActions.Awaiting(() => ResolverAuthVerifier.VerifyCredentialAsync(numericSubToken, poolJwkJson, "123", cfg, 100))
            .Should().ThrowAsync<VerifyException>()).Which.Code.Should().BeOneOf(ResolverAuthVerifier.ErrSubjectMismatch, ResolverAuthVerifier.ErrSignature);

        FluentActions.Invoking(() => new JwksClient(new VerifierConfig("https://server.internal/v1?x=1", aud)))
            .Should().Throw<ArgumentException>();
        FluentActions.Invoking(() => new JwksClient(new VerifierConfig("https://user@server.internal/v1", aud)))
            .Should().Throw<ArgumentException>();
    }

    [Fact]
    public async Task JwksClient_EvictsLeastRecentlyUsedEntriesAtCacheCap()
    {
        using var key = ECDsa.Create(ECCurve.NamedCurves.nistP521);
        var aud = ResolverAuthVerifier.CanonicalResolverAudience("https://resolver.internal");
        const long nowSec = 1790000100;

        using var auth = new CredentialVaultCallerAuth(new CredentialVaultCallerAuthOptions
        {
            JwksBase = "https://server.internal/v1/credential-vault",
            ExpectedAudience = aud,
            CacheCap = 2,
            Now = () => DateTimeOffset.FromUnixTimeSeconds(nowSec),
            Transport = (url, _, _) =>
            {
                var k = url[(url.LastIndexOf('/') + 1)..];
                return Task.FromResult(new JwksTransportResponse(200, Encoding.UTF8.GetBytes($"{{\"keys\":[{ExportPublicJwkJson(key, k)}]}}")));
            },
        });

        await auth.VerifyCallerAsync(MintEs512(key, "pool.k1.v1", aud, nowSec), "sbx-1");
        await auth.VerifyCallerAsync(MintEs512(key, "pool.k2.v1", aud, nowSec), "sbx-1");
        // Touch k1 so k2 becomes LRU, then insert k3 to evict k2.
        await auth.VerifyCallerAsync(MintEs512(key, "pool.k1.v1", aud, nowSec), "sbx-1");
        await auth.VerifyCallerAsync(MintEs512(key, "pool.k3.v1", aud, nowSec), "sbx-1");
        auth.JwksFetchCount.Should().Be(3);

        // k1 is still cached; k2 was evicted and requires a re-fetch.
        await auth.VerifyCallerAsync(MintEs512(key, "pool.k1.v1", aud, nowSec), "sbx-1");
        auth.JwksFetchCount.Should().Be(3);
        await auth.VerifyCallerAsync(MintEs512(key, "pool.k2.v1", aud, nowSec), "sbx-1");
        auth.JwksFetchCount.Should().Be(4);
    }
}
