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

using System.Collections.Concurrent;
using OpenSandbox;
using OpenSandbox.Core;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Xunit;
using Xunit.Abstractions;

namespace OpenSandbox.E2ETests;

/// <summary>
/// Thin C# SDK transport and serialization contract tests for /v1/isolated/*.
/// Exhaustive bwrap kernel isolation and overlay/bind matrices run in tests/python.
/// </summary>
[Collection("CSharp E2E Tests")]
public sealed class IsolatedSessionE2ETests : IAsyncLifetime
{
    private readonly E2ETestFixture _fixture;
    private readonly ITestOutputHelper _output;
    private Sandbox? _sandbox;

    public IsolatedSessionE2ETests(E2ETestFixture fixture, ITestOutputHelper output)
    {
        _fixture = fixture;
        _output = output;
    }

    private static string StdoutText(Execution exec)
        => string.Join("", exec.Logs.Stdout.Select(m => m.Text));

    private static async Task<IsolatedRunStatus> PollRunFinishedAsync(
        IIsolationSession session, string runId, int timeoutSeconds = 30)
    {
        var deadline = DateTimeOffset.UtcNow.AddSeconds(timeoutSeconds);
        while (DateTimeOffset.UtcNow < deadline)
        {
            var status = await session.GetRunStatusAsync(runId);
            if (!status.Running)
            {
                return status;
            }
            await Task.Delay(150);
        }
        throw new TimeoutException($"background run {runId} did not finish within {timeoutSeconds}s");
    }

    public async Task InitializeAsync()
    {
        _sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
        {
            Image = _fixture.DefaultImage,
            ConnectionConfig = _fixture.ConnectionConfig,
            Extensions = new Dictionary<string, string>
            {
                ["bootstrap.execd.isolation"] = "enable"
            }
        });

        var caps = await _sandbox.Isolation.CapabilitiesAsync();
        _output.WriteLine(
            $"Isolation capabilities: available={caps.Available} isolator={caps.Isolator} " +
            $"version={caps.Version} message={caps.Message}");
        Assert.True(caps.Available, $"Isolation NOT available: {caps.Message ?? "unknown reason"}");
    }

    public async Task DisposeAsync()
    {
        if (_sandbox != null)
        {
            await _sandbox.KillAsync();
            await _sandbox.DisposeAsync();
        }
    }

    [Fact]
    public async Task TestLifecycleAttachListAndDeleteContract()
    {
        var created = await _sandbox!.Isolation.CreateAsync(
            new CreateIsolatedSessionRequest(new IsolatedWorkspaceSpec("/tmp", "rw")));
        Assert.NotEmpty(created.SessionId);
        Assert.Equal("active", (await created.GetAsync()).Status);

        await created.RunAsync("printf 'cs-attached' > /tmp/cs-iso-attach.txt");

        var attached = await _sandbox.Isolation.AttachAsync(created.SessionId);
        Assert.Equal(created.SessionId, attached.SessionId);
        Assert.Equal("/tmp", attached.Info.Workspace?.Path);

        var listed = await _sandbox.Isolation.ListAsync();
        Assert.Contains(listed, item => item.SessionId == created.SessionId);

        var readExec = await attached.RunAsync("cat /tmp/cs-iso-attach.txt");
        Assert.Equal("cs-attached", StdoutText(readExec));

        await attached.DeleteAsync();

        await Assert.ThrowsAsync<SandboxApiException>(
            () => _sandbox.Isolation.AttachAsync("00000000-0000-0000-0000-000000000000"));
    }

    [Fact]
    public async Task TestForegroundStreamAndBackgroundCursorLogs()
    {
        var session = await _sandbox!.Isolation.CreateAsync(
            new CreateIsolatedSessionRequest(new IsolatedWorkspaceSpec("/tmp", "rw")));
        try
        {
            var streamed = new ConcurrentQueue<string>();
            var fg = await session.RunAsync(
                "printf 'cs-fg-%s' \"$ISO_VAR\"",
                new IsolatedRunOpts(new Dictionary<string, string> { ["ISO_VAR"] = "ok" }),
                new ExecutionHandlers
                {
                    OnStdout = msg =>
                    {
                        streamed.Enqueue(msg.Text);
                        return Task.CompletedTask;
                    }
                });
            Assert.Equal("cs-fg-ok", StdoutText(fg));
            Assert.Contains("cs-fg-ok", string.Concat(streamed));

            var bg = await session.RunBackgroundAsync("printf 'cs-bg-ok\\n'");
            Assert.NotEmpty(bg.RunId);
            var status = await PollRunFinishedAsync(session, bg.RunId);
            Assert.False(status.Running);
            Assert.Equal(0, status.ExitCode);

            var logs = await session.GetRunLogsAsync(bg.RunId);
            Assert.Contains("cs-bg-ok", logs.Text);
            Assert.True(logs.Cursor > 0);

            var remainder = await session.GetRunLogsAsync(bg.RunId, logs.Cursor);
            Assert.Equal(string.Empty, remainder.Text);
            Assert.Equal(logs.Cursor, remainder.Cursor);
        }
        finally
        {
            await session.DeleteAsync();
        }
    }

    [Fact]
    public async Task TestFilesWriteReadAndListDirectoryContract()
    {
        var session = await _sandbox!.Isolation.CreateAsync(
            new CreateIsolatedSessionRequest(new IsolatedWorkspaceSpec("/tmp", "rw")));
        try
        {
            var dirPath = $"/tmp/cs_iso_files_{DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()}";
            var filePath = $"{dirPath}/payload.txt";
            await _sandbox.Commands.RunAsync($"mkdir -p {dirPath}");

            await session.Files.WriteFilesAsync(new[]
            {
                new WriteEntry { Path = filePath, Data = "cs-isolated-content", Mode = 644 }
            });
            Assert.Equal("cs-isolated-content", await session.Files.ReadFileAsync(filePath));

            var entries = await session.Files.ListDirectoryAsync(dirPath, depth: 1);
            Assert.Contains(entries, entry => entry.Path.EndsWith("payload.txt", StringComparison.Ordinal));
        }
        finally
        {
            await session.DeleteAsync();
        }
    }
}
