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
using System.Text;
using System.Text.Json;
using FluentAssertions;
using Microsoft.Extensions.Logging.Abstractions;
using Moq;
using OpenSandbox.Adapters;
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Factory;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Xunit;

namespace OpenSandbox.Tests;

public class SandboxPoolRefCreateTests
{
    [Fact]
    public async Task CreateAsync_PoolOnly_OmitsImageEntrypointAndResourceLimits_AndKillWorks()
    {
        var handler = new PoolRefHttpHandler("""
            {
              "id": "sbx-pool-1",
              "status": { "state": "Running" },
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """);
        using var httpClient = new HttpClient(handler);
        var options = CreateBaseOptions(httpClient);
        options.Extensions = new Dictionary<string, string> { ["poolRef"] = "python-pool" };

        await using var sandbox = await Sandbox.CreateAsync(options);

        sandbox.Id.Should().Be("sbx-pool-1");
        handler.PostBodies.Should().ContainSingle();

        using var doc = JsonDocument.Parse(handler.PostBodies[0]);
        var root = doc.RootElement;
        root.TryGetProperty("image", out _).Should().BeFalse();
        root.TryGetProperty("snapshotId", out _).Should().BeFalse();
        root.TryGetProperty("entrypoint", out _).Should().BeFalse();
        root.TryGetProperty("resourceLimits", out _).Should().BeFalse();
        root.GetProperty("extensions").GetProperty("poolRef").GetString().Should().Be("python-pool");
        root.GetProperty("timeout").GetInt32().Should().Be(Constants.DefaultTimeoutSeconds);

        await sandbox.KillAsync();
        handler.DeletePaths.Should().Contain("/v1/sandboxes/sbx-pool-1");
    }

    [Fact]
    public async Task CreateAsync_PoolOnlyWithBlankSnapshotId_NormalizesSnapshotAway()
    {
        var handler = new PoolRefHttpHandler("""
            {
              "id": "sbx-pool-2",
              "status": { "state": "Running" },
              "entrypoint": null,
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """);
        using var httpClient = new HttpClient(handler);
        var options = CreateBaseOptions(httpClient);
        options.SnapshotId = "   ";
        options.Extensions = new Dictionary<string, string> { ["poolRef"] = "python-pool" };

        await using var sandbox = await Sandbox.CreateAsync(options);

        sandbox.Id.Should().Be("sbx-pool-2");
        using var doc = JsonDocument.Parse(handler.PostBodies[0]);
        var root = doc.RootElement;
        root.TryGetProperty("image", out _).Should().BeFalse();
        root.TryGetProperty("snapshotId", out _).Should().BeFalse();
        root.TryGetProperty("entrypoint", out _).Should().BeFalse();
        root.TryGetProperty("resourceLimits", out _).Should().BeFalse();
    }

    [Fact]
    public async Task CreateAsync_PoolWithExplicitEntrypointAndResource_PreservesCallerValues()
    {
        var handler = new PoolRefHttpHandler("""
            {
              "id": "sbx-pool-explicit",
              "status": { "state": "Running" },
              "entrypoint": ["python", "-m", "http.server"],
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """);
        using var httpClient = new HttpClient(handler);
        var options = CreateBaseOptions(httpClient);
        options.Entrypoint = ["python", "-m", "http.server"];
        options.Resource = new Dictionary<string, string> { ["cpu"] = "2", ["memory"] = "4Gi" };
        options.Extensions = new Dictionary<string, string> { ["poolRef"] = "*" };

        await using var sandbox = await Sandbox.CreateAsync(options);

        sandbox.Id.Should().Be("sbx-pool-explicit");
        using var doc = JsonDocument.Parse(handler.PostBodies[0]);
        var root = doc.RootElement;
        root.TryGetProperty("image", out _).Should().BeFalse();
        root.TryGetProperty("snapshotId", out _).Should().BeFalse();
        root.GetProperty("entrypoint").EnumerateArray().Select(e => e.GetString()).Should().Equal("python", "-m", "http.server");
        root.GetProperty("resourceLimits").GetProperty("cpu").GetString().Should().Be("2");
        root.GetProperty("resourceLimits").GetProperty("memory").GetString().Should().Be("4Gi");
        root.GetProperty("extensions").GetProperty("poolRef").GetString().Should().Be("*");
    }

    [Fact]
    public async Task CreateAsync_ImageWithPoolRef_KeepsImageDefaults()
    {
        var handler = new PoolRefHttpHandler("""
            {
              "id": "sbx-image-pool",
              "status": { "state": "Running" },
              "entrypoint": ["tail", "-f", "/dev/null"],
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """);
        using var httpClient = new HttpClient(handler);
        var options = CreateBaseOptions(httpClient);
        options.Image = "python:3.11";
        options.Extensions = new Dictionary<string, string> { ["poolRef"] = "python-pool" };

        await using var sandbox = await Sandbox.CreateAsync(options);

        sandbox.Id.Should().Be("sbx-image-pool");
        using var doc = JsonDocument.Parse(handler.PostBodies[0]);
        var root = doc.RootElement;
        root.GetProperty("image").GetProperty("uri").GetString().Should().Be("python:3.11");
        root.TryGetProperty("snapshotId", out _).Should().BeFalse();
        root.GetProperty("entrypoint").EnumerateArray().Select(e => e.GetString()).Should().Equal("tail", "-f", "/dev/null");
        root.GetProperty("resourceLimits").GetProperty("cpu").GetString().Should().Be("1");
        root.GetProperty("resourceLimits").GetProperty("memory").GetString().Should().Be("2Gi");
        root.GetProperty("extensions").GetProperty("poolRef").GetString().Should().Be("python-pool");
    }

    [Fact]
    public async Task CreateAsync_SnapshotResources_SerializesDefaultInheritAndPartialOverride()
    {
        const string responseBody = """
            {
              "id": "sbx-snap-1",
              "status": { "state": "Running" },
              "entrypoint": [],
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """;

        var cases = new (Action<SandboxCreateOptions> Configure, Dictionary<string, string?>? ExpectedLimits)[]
        {
            (
                opts => opts.SnapshotId = "snap-123",
                new Dictionary<string, string?> { ["cpu"] = "1", ["memory"] = "2Gi" }
            ),
            (
                opts =>
                {
                    opts.SnapshotId = "snap-123";
                    opts.InheritSnapshotResources = true;
                },
                null
            ),
            (
                opts =>
                {
                    opts.SnapshotId = "snap-123";
                    opts.InheritSnapshotResources = true;
                    opts.Resource = new Dictionary<string, string> { ["memory"] = "4Gi" };
                },
                new Dictionary<string, string?> { ["memory"] = "4Gi" }
            )
        };

        foreach (var (configure, expectedLimits) in cases)
        {
            var handler = new PoolRefHttpHandler(responseBody);
            using var httpClient = new HttpClient(handler);
            var options = CreateBaseOptions(httpClient);
            configure(options);

            await using var sandbox = await Sandbox.CreateAsync(options);

            handler.PostBodies.Should().ContainSingle();
            using var doc = JsonDocument.Parse(handler.PostBodies[0]);
            var root = doc.RootElement;
            root.GetProperty("snapshotId").GetString().Should().Be("snap-123");
            if (expectedLimits is null)
            {
                root.TryGetProperty("resourceLimits", out _).Should().BeFalse();
            }
            else
            {
                var actual = root.GetProperty("resourceLimits").EnumerateObject()
                    .ToDictionary(p => p.Name, p => p.Value.GetString());
                actual.Should().Equal(expectedLimits);
            }
        }
    }

    [Fact]
    public async Task CreateAsync_InvalidStartupSources_ThrowBeforeSendingHttp()
    {
        var cases = new List<Action<SandboxCreateOptions>>
        {
            _ => { },
            opts => opts.Extensions = new Dictionary<string, string> { ["poolRef"] = " " },
            opts =>
            {
                opts.SnapshotId = "snap-123";
                opts.Extensions = new Dictionary<string, string> { ["poolRef"] = "python-pool" };
            },
            opts =>
            {
                opts.Image = "ubuntu:latest";
                opts.SnapshotId = "snap-123";
            },
            opts =>
            {
                opts.InheritSnapshotResources = true;
                opts.Extensions = new Dictionary<string, string> { ["poolRef"] = "python-pool" };
            }
        };

        foreach (var configure in cases)
        {
            var handler = new PoolRefHttpHandler("""
                {
                  "id": "should-not-happen",
                  "status": { "state": "Running" },
                  "createdAt": "2026-03-14T12:00:00Z"
                }
                """);
            using var httpClient = new HttpClient(handler);
            var options = CreateBaseOptions(httpClient);
            configure(options);

            Func<Task> act = () => Sandbox.CreateAsync(options);
            await act.Should().ThrowAsync<InvalidArgumentException>();
            handler.PostBodies.Should().BeEmpty();
        }
    }

    [Fact]
    public async Task CreateAsync_Legacy202WithoutEntrypoint_AllowedOnlyForPoolOnlyWithoutExplicitEntrypoint()
    {
        const string noEntrypointBody = """
            {
              "id": "sbx-missing-entrypoint",
              "status": { "state": "Running" },
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """;

        var imageHandler = new PoolRefHttpHandler(noEntrypointBody);
        using (var httpClient = new HttpClient(imageHandler))
        {
            var options = CreateBaseOptions(httpClient);
            options.Image = "python:3.11";
            Func<Task> act = () => Sandbox.CreateAsync(options);
            await act.Should().ThrowAsync<Exception>();
        }

        var templateHandler = new PoolRefHttpHandler(noEntrypointBody);
        using (var httpClient = new HttpClient(templateHandler))
        {
            var options = new SandboxCreateFromTemplateOptions
            {
                TemplateId = "tpl-1",
                TimeoutSeconds = 60,
                ConnectionConfig = CreateConnectionConfig(),
                AdapterFactory = new PoolRefAdapterFactory(httpClient),
                SkipHealthCheck = true,
                Diagnostics = new SdkDiagnosticsOptions { LoggerFactory = NullLoggerFactory.Instance },
                Extensions = new Dictionary<string, string> { ["poolRef"] = "pool" }
            };
            Func<Task> act = () => Sandbox.CreateFromTemplateAsync(options);
            await act.Should().ThrowAsync<Exception>();
        }

        var missingIdHandler = new PoolRefHttpHandler("""
            {
              "status": { "state": "Running" },
              "createdAt": "2026-03-14T12:00:00Z"
            }
            """);
        using (var httpClient = new HttpClient(missingIdHandler))
        {
            var options = CreateBaseOptions(httpClient);
            options.Extensions = new Dictionary<string, string> { ["poolRef"] = "pool" };
            Func<Task> act = () => Sandbox.CreateAsync(options);
            await act.Should().ThrowAsync<Exception>();
        }
    }

    private static ConnectionConfig CreateConnectionConfig()
    {
        return new ConnectionConfig(new ConnectionConfigOptions
        {
            Domain = "127.0.0.1:8080",
            Protocol = ConnectionProtocol.Http
        });
    }

    private static SandboxCreateOptions CreateBaseOptions(HttpClient httpClient)
    {
        return new SandboxCreateOptions
        {
            ConnectionConfig = CreateConnectionConfig(),
            AdapterFactory = new PoolRefAdapterFactory(httpClient),
            SkipHealthCheck = true,
            Diagnostics = new SdkDiagnosticsOptions
            {
                LoggerFactory = NullLoggerFactory.Instance
            }
        };
    }

    private sealed class PoolRefAdapterFactory(HttpClient httpClient) : IAdapterFactory
    {
        public LifecycleStack CreateLifecycleStack(CreateLifecycleStackOptions options)
        {
            return new LifecycleStack
            {
                Sandboxes = new SandboxesAdapter(new HttpClientWrapper(httpClient, "http://127.0.0.1:8080/v1"))
            };
        }

        public ExecdStack CreateExecdStack(CreateExecdStackOptions options)
        {
            return new ExecdStack
            {
                Commands = new Mock<IExecdCommands>(MockBehavior.Loose).Object,
                Files = new Mock<ISandboxFiles>(MockBehavior.Loose).Object,
                Health = Mock.Of<IExecdHealth>(h => h.PingAsync(It.IsAny<CancellationToken>()) == Task.FromResult(true)),
                Metrics = new Mock<IExecdMetrics>(MockBehavior.Loose).Object,
                Isolation = new Mock<IIsolatedSessions>(MockBehavior.Loose).Object
            };
        }

        public EgressStack CreateEgressStack(CreateEgressStackOptions options)
        {
            return new EgressStack
            {
                Egress = new Mock<IEgress>(MockBehavior.Loose).Object
            };
        }

        public NetworkPolicyStack CreateNetworkPolicyStack(CreateNetworkPolicyStackOptions options)
        {
            return new NetworkPolicyStack
            {
                Egress = new Mock<IEgress>(MockBehavior.Loose).Object
            };
        }
    }

    private sealed class PoolRefHttpHandler(string createResponseJson) : HttpMessageHandler
    {
        public List<string> PostBodies { get; } = [];
        public List<string> DeletePaths { get; } = [];

        protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            var path = request.RequestUri?.AbsolutePath ?? string.Empty;

            if (request.Method == HttpMethod.Post && path.EndsWith("/sandboxes", StringComparison.Ordinal))
            {
                var body = request.Content != null
                    ? await request.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false)
                    : string.Empty;
                PostBodies.Add(body);
                return new HttpResponseMessage(HttpStatusCode.Accepted)
                {
                    Content = new StringContent(createResponseJson, Encoding.UTF8, "application/json")
                };
            }

            if (request.Method == HttpMethod.Get && path.Contains("/endpoints/", StringComparison.Ordinal))
            {
                return new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent("""{"endpoint":"127.0.0.1:44772","headers":{}}""", Encoding.UTF8, "application/json")
                };
            }

            if (request.Method == HttpMethod.Delete && path.Contains("/sandboxes/", StringComparison.Ordinal))
            {
                DeletePaths.Add(path);
                return new HttpResponseMessage(HttpStatusCode.NoContent);
            }

            return new HttpResponseMessage(HttpStatusCode.NotFound);
        }
    }
}
