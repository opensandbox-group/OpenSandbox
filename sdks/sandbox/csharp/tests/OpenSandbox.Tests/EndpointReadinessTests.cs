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

using OpenSandbox;
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Factory;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Moq;
using Xunit;

namespace OpenSandbox.Tests;

public class EndpointReadinessTests
{
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task SynchronousCustomOperationFinishesBeforeTimeoutIsReported(bool fails)
    {
        using var budget = new ReadinessBudget(0.05, default);
        var callerThread = Environment.CurrentManagedThreadId;
        var operationThread = 0;
        var finished = false;
        await Assert.ThrowsAsync<SandboxReadyTimeoutException>(() => budget.Run<bool>(_ =>
        {
            operationThread = Environment.CurrentManagedThreadId;
            Thread.Sleep(100);
            finished = true;
            if (fails) throw new InvalidOperationException("late failure");
            return Task.FromResult(true);
        }));
        Assert.Equal(callerThread, operationThread);
        Assert.True(finished);
    }

    [Fact]
    public async Task TimeoutStopsWaitingForUncooperativeTask()
    {
        using var budget = new ReadinessBudget(0.05, default);
        var work = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        try
        {
            await Assert.ThrowsAsync<SandboxReadyTimeoutException>(() => budget.Run(_ => work.Task).WaitAsync(TimeSpan.FromSeconds(2)));
            Assert.False(work.Task.IsCompleted);
        }
        finally
        {
            work.TrySetResult(true);
        }
    }

    private static SandboxApiException Unavailable(string code = "KUBERNETES::POD_IP_NOT_AVAILABLE", int status = 404) =>
        new("starting", statusCode: status, error: new SandboxError(code));

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task ConnectAndResumeResolveEachEndpointOnceAfterPublication(bool resume)
    {
        var calls = new List<int>();
        var sandboxes = new Mock<ISandboxes>();
        sandboxes.Setup(s => s.ResumeSandboxAsync("sb", It.IsAny<CancellationToken>())).Returns(Task.CompletedTask);
        sandboxes.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .Returns((string _, int port, bool _, CancellationToken _) =>
            {
                calls.Add(port);
                if (port == Constants.DefaultEgressPort && calls.Count < 4) throw Unavailable();
                return Task.FromResult(new Endpoint { EndpointAddress = "localhost:44772", Headers = new Dictionary<string, string> { ["token"] = "new" } });
            });
        var factory = Factory(sandboxes.Object);
        var options = new SandboxConnectOptions
        {
            SandboxId = "sb", AdapterFactory = factory.Object, ConnectionConfig = new ConnectionConfig(),
            SkipHealthCheck = true, HealthCheckPollingInterval = 1, ReadyTimeoutSeconds = 1
        };
        await using var sandbox = resume ? await Sandbox.ResumeAsync(options) : await Sandbox.ConnectAsync(options);
        Assert.Equal(new[] { Constants.DefaultExecdPort, Constants.DefaultEgressPort, Constants.DefaultEgressPort, Constants.DefaultEgressPort }, calls);
        factory.Verify(f => f.CreateExecdStack(It.Is<CreateExecdStackOptions>(o => o.ExecdHeaders!["token"] == "new")), Times.Once);
    }

    [Theory]
    [InlineData(0, 60, true)]
    [InlineData(-1, null, false)]
    public async Task ResumeByIdRejectsInvalidReadinessTimeoutBeforeDispatch(int readyTimeout, int? lifetime, bool skipHealthCheck)
    {
        var sandboxes = new Mock<ISandboxes>();
        sandboxes.As<IResumeSandboxWithTimeout>();
        var options = new SandboxConnectOptions
        {
            SandboxId = "sb", AdapterFactory = Factory(sandboxes.Object).Object,
            TimeoutSeconds = lifetime, ReadyTimeoutSeconds = readyTimeout, SkipHealthCheck = skipHealthCheck
        };

        var ex = await Assert.ThrowsAsync<InvalidArgumentException>(() => Sandbox.ResumeAsync(options));
        Assert.Contains($"got: {readyTimeout}", ex.Message);
        Assert.Empty(sandboxes.Invocations);
    }

    [Theory]
    [InlineData(0, null, false)]
    [InlineData(-1, 60, true)]
    public async Task InstanceResumeRejectsInvalidReadinessTimeoutBeforeDispatch(int readyTimeout, int? lifetime, bool skipHealthCheck)
    {
        var sandboxes = new Mock<ISandboxes>();
        sandboxes.As<IResumeSandboxWithTimeout>();
        sandboxes.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });
        await using var sandbox = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb", AdapterFactory = Factory(sandboxes.Object).Object, SkipHealthCheck = true
        });
        sandboxes.Invocations.Clear();

        var ex = await Assert.ThrowsAsync<InvalidArgumentException>(() => sandbox.ResumeAsync(new SandboxResumeOptions
        {
            TimeoutSeconds = lifetime, ReadyTimeoutSeconds = readyTimeout, SkipHealthCheck = skipHealthCheck
        }));
        Assert.Contains($"got: {readyTimeout}", ex.Message);
        Assert.Empty(sandboxes.Invocations);
    }

    [Fact]
    public async Task ResumeForwardsTimeoutSecondsIndependentlyOfReadinessBudget()
    {
        var sandboxes = new Mock<ISandboxes>();
        var resume = sandboxes.As<IResumeSandboxWithTimeout>();
        sandboxes.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });

        await using var sandbox = await Sandbox.ResumeAsync(new SandboxConnectOptions
        {
            SandboxId = "sb", AdapterFactory = Factory(sandboxes.Object).Object,
            TimeoutSeconds = 3600, ReadyTimeoutSeconds = 5, SkipHealthCheck = true
        });
        resume.Verify(s => s.ResumeSandboxWithTimeoutAsync("sb", 3600, It.IsAny<CancellationToken>()), Times.Once);

        await using var resumed = await sandbox.ResumeAsync(new SandboxResumeOptions
        {
            TimeoutSeconds = 600, ReadyTimeoutSeconds = 5, SkipHealthCheck = true
        });
        resume.Verify(s => s.ResumeSandboxWithTimeoutAsync("sb", 600, It.IsAny<CancellationToken>()), Times.Once);
    }

    [Fact]
    public async Task PauseForwardsOptimizeToCapableAdapterAndFallsBackOnLegacyAdapter()
    {
        var capable = new Mock<ISandboxes>();
        var pauseWithOptions = capable.As<IPauseSandboxWithOptions>();
        capable.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });
        capable.Setup(s => s.PauseSandboxAsync("sb", It.IsAny<CancellationToken>())).Returns(Task.CompletedTask);
        pauseWithOptions.Setup(s => s.PauseSandboxWithOptionsAsync("sb", true, It.IsAny<CancellationToken>()))
            .Returns(Task.CompletedTask);

        await using var sandbox = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(capable.Object).Object,
            ConnectionConfig = new ConnectionConfig(),
            SkipHealthCheck = true
        });
        await sandbox.PauseAsync(optimize: false);
        await sandbox.PauseAsync(optimize: true);

        await using var manager = SandboxManager.Create(new SandboxManagerOptions
        {
            AdapterFactory = Factory(capable.Object).Object,
            ConnectionConfig = new ConnectionConfig()
        });
        await manager.PauseSandboxAsync("sb", optimize: false);
        await manager.PauseSandboxAsync("sb", optimize: true);

        capable.Verify(s => s.PauseSandboxAsync("sb", It.IsAny<CancellationToken>()), Times.Exactly(2));
        pauseWithOptions.Verify(s => s.PauseSandboxWithOptionsAsync("sb", true, It.IsAny<CancellationToken>()), Times.Exactly(2));

        var legacy = new Mock<ISandboxes>();
        legacy.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });
        legacy.Setup(s => s.PauseSandboxAsync("sb", It.IsAny<CancellationToken>())).Returns(Task.CompletedTask);

        await using var legacySandbox = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(legacy.Object).Object,
            ConnectionConfig = new ConnectionConfig(),
            SkipHealthCheck = true
        });
        await legacySandbox.PauseAsync(optimize: false);
        await Assert.ThrowsAsync<NotSupportedException>(() => legacySandbox.PauseAsync(optimize: true));

        await using var legacyManager = SandboxManager.Create(new SandboxManagerOptions
        {
            AdapterFactory = Factory(legacy.Object).Object,
            ConnectionConfig = new ConnectionConfig()
        });
        await legacyManager.PauseSandboxAsync("sb", optimize: false);
        await Assert.ThrowsAsync<NotSupportedException>(() => legacyManager.PauseSandboxAsync("sb", optimize: true));

        legacy.Verify(s => s.PauseSandboxAsync("sb", It.IsAny<CancellationToken>()), Times.Exactly(2));
    }

    [Theory]
    [InlineData("SANDBOX_NOT_FOUND", 404)]
    [InlineData("KUBERNETES::POD_IP_NOT_AVAILABLE", 401)]
    [InlineData("KUBERNETES::POD_IP_NOT_AVAILABLE", 403)]
    public async Task PermanentErrorsAreUnchanged(string code, int status)
    {
        using var budget = new ReadinessBudget(1, default);
        var error = Unavailable(code, status);
        var calls = 0;
        var actual = await Assert.ThrowsAsync<SandboxApiException>(() => budget.Endpoint<int>(_ => { calls++; throw error; }, 1));
        Assert.Same(error, actual);
        Assert.Equal(1, calls);
    }

    [Fact]
    public async Task TimeoutRetainsLastErrorAndCancellationRetainsToken()
    {
        var error = Unavailable();
        using (var budget = new ReadinessBudget(0.02, default))
        {
            var actual = await Assert.ThrowsAsync<SandboxReadyTimeoutException>(() => budget.Endpoint<int>(_ => throw error, 1));
            Assert.Same(error, actual.InnerException);
        }
        using var caller = new CancellationTokenSource();
        using var cancelled = new ReadinessBudget(1, caller.Token);
        var task = cancelled.Endpoint<int>(_ => { caller.Cancel(); throw error; }, 1000);
        var cancellation = await Assert.ThrowsAnyAsync<OperationCanceledException>(() => task);
        Assert.Equal(caller.Token, cancellation.CancellationToken);
    }

    [Fact]
    public void HealthTimeoutDoesNotReportPreviousEndpointError()
    {
        using var budget = new ReadinessBudget(0, default);
        budget.Record(Unavailable());
        budget.HealthContext("test health context");

        var error = Assert.Throws<SandboxReadyTimeoutException>(() => budget.Remaining());
        Assert.Null(error.InnerException);
        Assert.DoesNotContain("starting", error.Message);
        Assert.Contains("health check timed out", error.Message);
    }

    [Fact]
    public async Task ConnectSharesOneBudgetAcrossEndpointsAndHealth()
    {
        var lifecycle = new Mock<ISandboxes>();
        lifecycle.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .Returns(async (string _, int port, bool _, CancellationToken token) =>
            {
                if (port == Constants.DefaultExecdPort) await Task.Delay(600, token);
                return new Endpoint { EndpointAddress = "localhost:44772" };
            });
        var health = new Mock<IExecdHealth>();
        health.Setup(h => h.PingAsync(It.IsAny<CancellationToken>())).Returns(async (CancellationToken token) =>
        {
            await Task.Delay(Timeout.Infinite, token);
            return true;
        });
        var started = System.Diagnostics.Stopwatch.StartNew();
        await Assert.ThrowsAsync<SandboxReadyTimeoutException>(() => Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb", AdapterFactory = Factory(lifecycle.Object, health.Object).Object, ReadyTimeoutSeconds = 1
        }));
        Assert.True(started.ElapsedMilliseconds < 1400);
        health.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);
    }

    [Fact]
    public async Task CreateSharesOneBudgetAcrossEndpointsAndHealth()
    {
        // Same one-budget contract as the connect test, for the create flow.
        var lifecycle = new Mock<ISandboxes>();
        lifecycle.Setup(s => s.CreateSandboxAsync(It.IsAny<CreateSandboxRequest>(), It.IsAny<CancellationToken>()))
            .ReturnsAsync(new CreateSandboxResponse
            {
                Id = "sb",
                Status = new SandboxStatus { State = "Running" },
                CreatedAt = DateTime.UtcNow,
                Entrypoint = ["/bin/sh"],
            });
        lifecycle.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .Returns(async (string _, int port, bool _, CancellationToken token) =>
            {
                if (port == Constants.DefaultExecdPort) await Task.Delay(600, token);
                return new Endpoint { EndpointAddress = "localhost:44772" };
            });
        var health = new Mock<IExecdHealth>();
        health.Setup(h => h.PingAsync(It.IsAny<CancellationToken>())).Returns(async (CancellationToken token) =>
        {
            await Task.Delay(Timeout.Infinite, token);
            return true;
        });
        var started = System.Diagnostics.Stopwatch.StartNew();
        await Assert.ThrowsAsync<SandboxReadyTimeoutException>(() => Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions
        {
            TemplateId = "tpl",
            TimeoutSeconds = 60,
            AdapterFactory = Factory(lifecycle.Object, health.Object).Object,
            ReadyTimeoutSeconds = 1
        }));
        Assert.True(started.ElapsedMilliseconds < 1400);
        health.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);
    }

    private static Mock<IAdapterFactory> Factory(ISandboxes sandboxes, IExecdHealth? health = null)
    {
        var factory = new Mock<IAdapterFactory>();
        factory.Setup(f => f.CreateLifecycleStack(It.IsAny<CreateLifecycleStackOptions>())).Returns(new LifecycleStack { Sandboxes = sandboxes });
        factory.Setup(f => f.CreateExecdStack(It.IsAny<CreateExecdStackOptions>())).Returns(new ExecdStack
        {
            Commands = Mock.Of<IExecdCommands>(), Files = Mock.Of<ISandboxFiles>(), Health = health ?? Mock.Of<IExecdHealth>(),
            Metrics = Mock.Of<IExecdMetrics>(), Isolation = Mock.Of<IIsolatedSessions>()
        });
        factory.Setup(f => f.CreateEgressStack(It.IsAny<CreateEgressStackOptions>())).Returns(new EgressStack { Egress = Mock.Of<IEgress>() });
        // Template-backed create flows route egress through this stack.
        factory.Setup(f => f.CreateNetworkPolicyStack(It.IsAny<CreateNetworkPolicyStackOptions>()))
            .Returns(new NetworkPolicyStack { Egress = Mock.Of<IEgress>() });
        return factory;
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task ProbeLocalCancellationIsRetriedByBothEntryPoints(bool standalone)
    {
        var lifecycle = new Mock<ISandboxes>();
        lifecycle.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });
        var attempts = 0;
        async Task<bool> Probe(Sandbox _)
        {
            if (++attempts == 1)
            {
                using var local = new CancellationTokenSource(10);
                await Task.Delay(1000, local.Token);
            }
            return true;
        }
        await using var sandbox = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb", AdapterFactory = Factory(lifecycle.Object).Object,
            ReadyTimeoutSeconds = 1, HealthCheckPollingInterval = 1,
            SkipHealthCheck = standalone, HealthCheck = Probe
        });
        if (standalone)
            await sandbox.WaitUntilReadyAsync(new WaitUntilReadyOptions
            {
                ReadyTimeoutSeconds = 1, PollingIntervalMillis = 1, HealthCheck = Probe
            });
        Assert.Equal(2, attempts);
    }

    [Theory]
    [InlineData(401)]
    [InlineData(403)]
    public async Task BuiltInReadinessFailsFastOnAuthErrorsAcrossEntryPoints(int statusCode)
    {
        var authError = new SandboxApiException(
            $"HTTP {statusCode}",
            statusCode: statusCode,
            requestId: "req-auth",
            error: new SandboxError("UNAUTHORIZED", "invalid token"));

        // CreateAsync cleans up the created sandbox and rethrows the original auth error after 1 attempt.
        var createLifecycle = new Mock<ISandboxes>();
        createLifecycle.Setup(s => s.CreateSandboxAsync(It.IsAny<CreateSandboxRequest>(), It.IsAny<CancellationToken>()))
            .ReturnsAsync(new CreateSandboxResponse
            {
                Id = "sb-create",
                Status = new SandboxStatus { State = "Running" },
                CreatedAt = DateTime.UtcNow,
                Entrypoint = ["/bin/sh"],
            });
        createLifecycle.Setup(s => s.GetSandboxEndpointAsync("sb-create", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });
        var createHealth = new Mock<IExecdHealth>();
        createHealth.Setup(h => h.PingAsync(It.IsAny<CancellationToken>())).ThrowsAsync(authError);

        var actualCreate = await Assert.ThrowsAsync<SandboxApiException>(() => Sandbox.CreateAsync(new SandboxCreateOptions
        {
            Image = "ubuntu:latest",
            AdapterFactory = Factory(createLifecycle.Object, createHealth.Object).Object,
            ReadyTimeoutSeconds = 10,
            HealthCheckPollingInterval = 1,
        }));
        Assert.Same(authError, actualCreate);
        createHealth.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);
        createLifecycle.Verify(s => s.DeleteSandboxAsync("sb-create", It.IsAny<CancellationToken>()), Times.Once);

        // CreateFromTemplateAsync cleans up and rethrows after 1 attempt.
        var tplLifecycle = new Mock<ISandboxes>();
        tplLifecycle.Setup(s => s.CreateSandboxAsync(It.IsAny<CreateSandboxRequest>(), It.IsAny<CancellationToken>()))
            .ReturnsAsync(new CreateSandboxResponse
            {
                Id = "sb-tpl",
                Status = new SandboxStatus { State = "Running" },
                CreatedAt = DateTime.UtcNow,
                Entrypoint = ["/bin/sh"],
            });
        tplLifecycle.Setup(s => s.GetSandboxEndpointAsync("sb-tpl", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772", Origin = SandboxOrigin.Template });
        var tplHealth = new Mock<IExecdHealth>();
        tplHealth.Setup(h => h.PingAsync(It.IsAny<CancellationToken>())).ThrowsAsync(authError);

        var actualTpl = await Assert.ThrowsAsync<SandboxApiException>(() => Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions
        {
            TemplateId = "tpl-1",
            TimeoutSeconds = 60,
            AdapterFactory = Factory(tplLifecycle.Object, tplHealth.Object).Object,
            ReadyTimeoutSeconds = 10,
            HealthCheckPollingInterval = 1,
        }));
        Assert.Same(authError, actualTpl);
        tplHealth.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);
        tplLifecycle.Verify(s => s.DeleteSandboxAsync("sb-tpl", It.IsAny<CancellationToken>()), Times.Once);

        // ConnectAsync and static ResumeAsync rethrow after 1 attempt.
        var connectLifecycle = new Mock<ISandboxes>();
        connectLifecycle.Setup(s => s.ResumeSandboxAsync("sb", It.IsAny<CancellationToken>())).Returns(Task.CompletedTask);
        connectLifecycle.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });
        var connectHealth = new Mock<IExecdHealth>();
        connectHealth.Setup(h => h.PingAsync(It.IsAny<CancellationToken>())).ThrowsAsync(authError);

        var actualConnect = await Assert.ThrowsAsync<SandboxApiException>(() => Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(connectLifecycle.Object, connectHealth.Object).Object,
            ReadyTimeoutSeconds = 10,
            HealthCheckPollingInterval = 1,
        }));
        Assert.Same(authError, actualConnect);
        connectHealth.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);

        connectHealth.Invocations.Clear();
        var actualResume = await Assert.ThrowsAsync<SandboxApiException>(() => Sandbox.ResumeAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(connectLifecycle.Object, connectHealth.Object).Object,
            ReadyTimeoutSeconds = 10,
            HealthCheckPollingInterval = 1,
        }));
        Assert.Same(authError, actualResume);
        connectHealth.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);

        // WaitUntilReadyAsync and instance ResumeAsync rethrow after 1 attempt, while IsHealthyAsync still returns false.
        await using var sandbox = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(connectLifecycle.Object, connectHealth.Object).Object,
            SkipHealthCheck = true,
        });

        connectHealth.Invocations.Clear();
        var actualWait = await Assert.ThrowsAsync<SandboxApiException>(() => sandbox.WaitUntilReadyAsync(new WaitUntilReadyOptions
        {
            ReadyTimeoutSeconds = 10,
            PollingIntervalMillis = 1,
        }));
        Assert.Same(authError, actualWait);
        connectHealth.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);

        connectHealth.Invocations.Clear();
        var actualInstanceResume = await Assert.ThrowsAsync<SandboxApiException>(() => sandbox.ResumeAsync(new SandboxResumeOptions
        {
            ReadyTimeoutSeconds = 10,
            HealthCheckPollingInterval = 1,
        }));
        Assert.Same(authError, actualInstanceResume);
        connectHealth.Verify(h => h.PingAsync(It.IsAny<CancellationToken>()), Times.Once);

        Assert.False(await sandbox.IsHealthyAsync());
    }

    [Theory]
    [InlineData(401)]
    [InlineData(403)]
    public async Task CustomHealthCheckRetriesAuthErrorsUntilSuccessOrTimeout(int statusCode)
    {
        var authError = new SandboxApiException($"HTTP {statusCode}", statusCode: statusCode);
        var lifecycle = new Mock<ISandboxes>();
        lifecycle.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "localhost:44772" });

        var attempts = 0;
        await using var sandbox = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(lifecycle.Object).Object,
            ReadyTimeoutSeconds = 5,
            HealthCheckPollingInterval = 1,
            HealthCheck = _ => ++attempts < 2 ? Task.FromException<bool>(authError) : Task.FromResult(true),
        });
        Assert.Equal(2, attempts);

        var timeoutAttempts = 0;
        var timeoutEx = await Assert.ThrowsAsync<SandboxReadyTimeoutException>(() => sandbox.WaitUntilReadyAsync(new WaitUntilReadyOptions
        {
            ReadyTimeoutSeconds = 1,
            PollingIntervalMillis = 1,
            HealthCheck = _ =>
            {
                timeoutAttempts++;
                return Task.FromException<bool>(authError);
            },
        }));
        Assert.True(timeoutAttempts > 1);
        Assert.Same(authError, timeoutEx.InnerException);
    }

    [Theory]
    [InlineData(System.Net.HttpStatusCode.Unauthorized, 401)]
    [InlineData(System.Net.HttpStatusCode.Forbidden, 403)]
    public async Task HealthAdapterToSandboxReadinessFailsFastEndToEnd(System.Net.HttpStatusCode statusCode, int expectedStatus)
    {
        var calls = 0;
        using var httpClient = new HttpClient(new AuthRejectHandler(statusCode, () => calls++));
        var healthAdapter = new OpenSandbox.Adapters.HealthAdapter(new HttpClientWrapper(httpClient, "http://execd.test"));

        var lifecycle = new Mock<ISandboxes>();
        lifecycle.Setup(s => s.GetSandboxEndpointAsync("sb", It.IsAny<int>(), false, It.IsAny<CancellationToken>()))
            .ReturnsAsync(new Endpoint { EndpointAddress = "execd.test" });

        var ex = await Assert.ThrowsAsync<SandboxApiException>(() => Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sb",
            AdapterFactory = Factory(lifecycle.Object, healthAdapter).Object,
            ReadyTimeoutSeconds = 10,
            HealthCheckPollingInterval = 1,
        }));
        Assert.Equal(expectedStatus, ex.StatusCode);
        Assert.Equal(1, calls);
    }

    private sealed class AuthRejectHandler : HttpMessageHandler
    {
        private readonly System.Net.HttpStatusCode _statusCode;
        private readonly Action _onSend;

        public AuthRejectHandler(System.Net.HttpStatusCode statusCode, Action onSend)
        {
            _statusCode = statusCode;
            _onSend = onSend;
        }

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            _onSend();
            return Task.FromResult(new HttpResponseMessage(_statusCode)
            {
                Content = new StringContent("""{"code":"UNAUTHORIZED","message":"denied"}""", System.Text.Encoding.UTF8, "application/json")
            });
        }
    }

}
