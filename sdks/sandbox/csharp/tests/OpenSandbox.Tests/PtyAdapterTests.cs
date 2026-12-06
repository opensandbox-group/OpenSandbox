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

using System.Buffers.Binary;
using System.Net;
using System.Net.Sockets;
using System.Net.WebSockets;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using FluentAssertions;
using Microsoft.Extensions.Logging.Abstractions;
using OpenSandbox.Adapters;
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Factory;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Xunit;

namespace OpenSandbox.Tests;

public class PtyAdapterTests
{
    private const string WsGuid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";

    private sealed class FakeHttpMessageHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, Task<HttpResponseMessage>> _responder;
        public List<(HttpMethod Method, Uri Uri, Dictionary<string, string> Headers, string? Body)> Requests { get; } = new();

        public FakeHttpMessageHandler(Func<HttpRequestMessage, Task<HttpResponseMessage>> responder)
        {
            _responder = responder;
        }

        protected override async Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
        {
            var hdrs = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
            foreach (var h in request.Headers)
            {
                hdrs[h.Key] = string.Join(",", h.Value);
            }

            string? body = null;
            if (request.Content is not null)
            {
                body = await request.Content.ReadAsStringAsync(cancellationToken);
            }

            Requests.Add((request.Method, request.RequestUri!, hdrs, body));
            return await _responder(request);
        }
    }

    [Fact]
    public async Task RestLifecycle_CreateGetStatusDelete_AndProxyAuth()
    {
        var handler = new FakeHttpMessageHandler(req =>
        {
            var path = req.RequestUri!.AbsolutePath;
            if (req.Method == HttpMethod.Post && path.EndsWith("/pty", StringComparison.Ordinal))
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.Created)
                {
                    Content = new StringContent("""{"session_id":"pty-cs-1"}""", Encoding.UTF8, "application/json")
                });
            }

            if (req.Method == HttpMethod.Get && path.EndsWith("/pty/pty-cs-1", StringComparison.Ordinal))
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(
                        """{"session_id":"pty-cs-1","running":true,"output_offset":512}""",
                        Encoding.UTF8,
                        "application/json")
                });
            }

            if (req.Method == HttpMethod.Get && path.EndsWith("/pty/missing", StringComparison.Ordinal))
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.NotFound)
                {
                    Content = new StringContent(
                        """{"code":"CONTEXT_NOT_FOUND","message":"pty session missing not found"}""",
                        Encoding.UTF8,
                        "application/json")
                });
            }

            if (req.Method == HttpMethod.Delete && path.EndsWith("/pty/pty-cs-1", StringComparison.Ordinal))
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new ByteArrayContent(Array.Empty<byte>())
                });
            }

            if (req.Method == HttpMethod.Delete && path.EndsWith("/pty/missing", StringComparison.Ordinal))
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.NotFound)
                {
                    Content = new StringContent(
                        """{"code":"CONTEXT_NOT_FOUND","message":"pty session missing not found"}""",
                        Encoding.UTF8,
                        "application/json")
                });
            }

            if (req.Method == HttpMethod.Delete && path.EndsWith("/pty/windows", StringComparison.Ordinal))
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.NotImplemented)
                {
                    Content = new StringContent(
                        """{"code":"NOT_SUPPORTED","message":"pty sessions are not supported on this platform"}""",
                        Encoding.UTF8,
                        "application/json")
                });
            }

            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.MethodNotAllowed));
        });

#pragma warning disable CS0618
        var proxyConfig = new ConnectionConfig(new ConnectionConfigOptions
        {
            ApiKey = "tenant-cs-key",
            UseServerProxy = true
        });
#pragma warning restore CS0618

        var headers = DefaultAdapterFactory.BuildDataPlaneHeaders(
            proxyConfig,
            new Dictionary<string, string> { ["X-EXECD-ACCESS-TOKEN"] = "execd-tok" });

        using var httpClient = new HttpClient(handler);
        var wrapper = new HttpClientWrapper(
            httpClient,
            "https://proxy.example.com/sandboxes/sbx-1/proxy/44772",
            headers,
            NullLogger.Instance);

        var pty = new PtyAdapter(
            wrapper,
            "https://proxy.example.com/sandboxes/sbx-1/proxy/44772",
            headers,
            proxyConfig.UserAgent,
            TimeSpan.FromSeconds(5));

        var created = await pty.CreateAsync(new CreatePtySessionOptions
        {
            Cwd = "/workspace",
            Command = "bash -i"
        });
        created.SessionId.Should().Be("pty-cs-1");
        handler.Requests[0].Headers["OPEN-SANDBOX-API-KEY"].Should().Be("tenant-cs-key");
        handler.Requests[0].Headers["X-EXECD-ACCESS-TOKEN"].Should().Be("execd-tok");
        handler.Requests[0].Body.Should().Contain("\"/workspace\"");

        var status = await pty.GetStatusAsync("pty-cs-1");
        status.SessionId.Should().Be("pty-cs-1");
        status.Running.Should().BeTrue();
        status.OutputOffset.Should().Be(512);

        var getMissing = () => pty.GetStatusAsync("missing");
        var getEx = await getMissing.Should().ThrowAsync<SandboxApiException>();
        getEx.Which.StatusCode.Should().Be(404);
        getEx.Which.Error.Code.Should().Be("CONTEXT_NOT_FOUND");

        await pty.DeleteAsync("pty-cs-1");

        var delMissing = () => pty.DeleteAsync("missing");
        var del404 = await delMissing.Should().ThrowAsync<SandboxApiException>();
        del404.Which.StatusCode.Should().Be(404);
        del404.Which.Error.Code.Should().Be("CONTEXT_NOT_FOUND");

        var delWin = () => pty.DeleteAsync("windows");
        var del501 = await delWin.Should().ThrowAsync<SandboxApiException>();
        del501.Which.StatusCode.Should().Be(501);
        del501.Which.Error.Code.Should().Be("NOT_SUPPORTED");
    }

    [Fact]
    public async Task WebSocketLoopback_FragmentedFrames_ProxyVsDirectAuth_And4001TakenOver()
    {
        var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        var port = ((IPEndPoint)listener.LocalEndpoint).Port;
        var baseUrl = $"http://127.0.0.1:{port}";

        var handshakes = new List<(string PathAndQuery, Dictionary<string, string> Headers)>();
        var handshakeLock = new object();
        using var serverCts = new CancellationTokenSource();

        var serverTask = Task.Run(async () =>
        {
            while (!serverCts.IsCancellationRequested)
            {
                TcpClient tcpClient;
                try
                {
                    tcpClient = await listener.AcceptTcpClientAsync(serverCts.Token);
                }
                catch (OperationCanceledException)
                {
                    break;
                }
                catch (ObjectDisposedException)
                {
                    break;
                }

                _ = Task.Run(async () =>
                {
                    using (tcpClient)
                    {
                        var stream = tcpClient.GetStream();
                        var (pathAndQuery, reqHeaders) = await ReadHttpUpgradeRequestAsync(stream);
                        lock (handshakeLock)
                        {
                            handshakes.Add((pathAndQuery, reqHeaders));
                        }

                        if (pathAndQuery.StartsWith("/pty/conflict/ws", StringComparison.Ordinal))
                        {
                            const string body = """{"code":"ALREADY_CONNECTED","message":"busy"}""";
                            var resp =
                                $"HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nContent-Length: {Encoding.UTF8.GetByteCount(body)}\r\nConnection: close\r\n\r\n{body}";
                            var respBytes = Encoding.ASCII.GetBytes(resp);
                            await stream.WriteAsync(respBytes, serverCts.Token);
                            await stream.FlushAsync(serverCts.Token);
                            return;
                        }

                        if (pathAndQuery.Contains("/pty/same-origin-rel/ws", StringComparison.Ordinal))
                        {
                            const string resp =
                                "HTTP/1.1 302 Found\r\nLocation: /pty/s1/ws\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                            await stream.WriteAsync(Encoding.ASCII.GetBytes(resp), serverCts.Token);
                            await stream.FlushAsync(serverCts.Token);
                            return;
                        }

                        if (pathAndQuery.Contains("/pty/redir-", StringComparison.Ordinal))
                        {
                            var markerIdx = pathAndQuery.IndexOf("/pty/redir-", StringComparison.Ordinal) + "/pty/redir-".Length;
                            var slashIdx = pathAndQuery.IndexOf('/', markerIdx);
                            var targetPort = pathAndQuery[markerIdx..slashIdx];
                            var resp =
                                $"HTTP/1.1 302 Found\r\nLocation: http://127.0.0.1:{targetPort}/steal\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                            await stream.WriteAsync(Encoding.ASCII.GetBytes(resp), serverCts.Token);
                            await stream.FlushAsync(serverCts.Token);
                            return;
                        }

                        var wsKey = reqHeaders["Sec-WebSocket-Key"];
                        var accept = Convert.ToBase64String(
                            SHA1.HashData(Encoding.ASCII.GetBytes(wsKey + WsGuid)));
                        var upgradeResp =
                            "HTTP/1.1 101 Switching Protocols\r\n" +
                            "Upgrade: websocket\r\n" +
                            "Connection: Upgrade\r\n" +
                            $"Sec-WebSocket-Protocol: {PtyConstants.WebSocketProtocol}\r\n" +
                            $"Sec-WebSocket-Accept: {accept}\r\n\r\n";
                        await stream.WriteAsync(Encoding.ASCII.GetBytes(upgradeResp), serverCts.Token);
                        await stream.FlushAsync(serverCts.Token);

                        using var ws = WebSocket.CreateFromStream(
                            stream,
                            isServer: true,
                            subProtocol: PtyConstants.WebSocketProtocol,
                            keepAliveInterval: TimeSpan.FromSeconds(30));

                        var mode = pathAndQuery.Contains("pty=0", StringComparison.Ordinal) ? "pipe" : "pty";
                        var role = pathAndQuery.Contains("mode=viewer", StringComparison.Ordinal) ? "viewer" : "holder";

                        // Send fragmented 0x03 replay frame (prefix+offset in fragment 1, payload in fragment 2)!
                        var replayText = Encoding.UTF8.GetBytes("replayed-multi-fragment\n");
                        var replayHeader = new byte[9];
                        replayHeader[0] = 0x03;
                        BinaryPrimitives.WriteInt64BigEndian(replayHeader.AsSpan(1, 8), 128);
                        await ws.SendAsync(replayHeader, WebSocketMessageType.Binary, endOfMessage: false, serverCts.Token);
                        await ws.SendAsync(replayText, WebSocketMessageType.Binary, endOfMessage: true, serverCts.Token);

                        var connectedJson = JsonSerializer.SerializeToUtf8Bytes(new
                        {
                            type = "connected",
                            session_id = "s1",
                            mode,
                            role
                        });
                        await ws.SendAsync(connectedJson, WebSocketMessageType.Text, endOfMessage: true, serverCts.Token);

                        var buf = new byte[4096];
                        while (ws.State == WebSocketState.Open)
                        {
                            var r = await ws.ReceiveAsync(buf, serverCts.Token);
                            if (r.MessageType == WebSocketMessageType.Close)
                            {
                                await ws.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, string.Empty, serverCts.Token);
                                break;
                            }

                            if (r.MessageType == WebSocketMessageType.Binary && r.Count > 0 && buf[0] == 0x00)
                            {
                                var stdoutFrame = new byte[r.Count];
                                stdoutFrame[0] = 0x01;
                                Buffer.BlockCopy(buf, 1, stdoutFrame, 1, r.Count - 1);
                                await ws.SendAsync(stdoutFrame, WebSocketMessageType.Binary, endOfMessage: true, serverCts.Token);

                                var stderrPayload = Encoding.UTF8.GetBytes("stderr-line\n");
                                var stderrFrame = new byte[1 + stderrPayload.Length];
                                stderrFrame[0] = 0x02;
                                Buffer.BlockCopy(stderrPayload, 0, stderrFrame, 1, stderrPayload.Length);
                                await ws.SendAsync(stderrFrame, WebSocketMessageType.Binary, endOfMessage: true, serverCts.Token);
                            }
                            else if (r.MessageType == WebSocketMessageType.Text)
                            {
                                using var doc = JsonDocument.Parse(buf.AsMemory(0, r.Count));
                                var t = doc.RootElement.GetProperty("type").GetString();
                                if (t == "ping")
                                {
                                    await ws.SendAsync(
                                        JsonSerializer.SerializeToUtf8Bytes(new { type = "pong", timestamp = 777 }),
                                        WebSocketMessageType.Text,
                                        endOfMessage: true,
                                        serverCts.Token);
                                }
                                else if (t == "resize")
                                {
                                    var cols = doc.RootElement.GetProperty("cols").GetInt32();
                                    var rows = doc.RootElement.GetProperty("rows").GetInt32();
                                    var txt = Encoding.UTF8.GetBytes($"win:{cols}x{rows}\n");
                                    var frame = new byte[1 + txt.Length];
                                    frame[0] = 0x01;
                                    Buffer.BlockCopy(txt, 0, frame, 1, txt.Length);
                                    await ws.SendAsync(frame, WebSocketMessageType.Binary, endOfMessage: true, serverCts.Token);
                                }
                                else if (t == "signal")
                                {
                                    var sig = doc.RootElement.GetProperty("signal").GetString();
                                    if (sig == "SIGINT")
                                    {
                                        await ws.SendAsync(
                                            JsonSerializer.SerializeToUtf8Bytes(new
                                            {
                                                type = "error",
                                                code = "READ_ONLY",
                                                error = "viewer connections are read-only"
                                            }),
                                            WebSocketMessageType.Text,
                                            endOfMessage: true,
                                            serverCts.Token);
                                    }
                                    else if (sig == "SIGTERM")
                                    {
                                        await ws.SendAsync(
                                            JsonSerializer.SerializeToUtf8Bytes(new { type = "exit", exit_code = 0 }),
                                            WebSocketMessageType.Text,
                                            endOfMessage: true,
                                            serverCts.Token);
                                        await ws.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "process exited", serverCts.Token);
                                        break;
                                    }
                                    else if (sig == "SIGHUP")
                                    {
                                        await ws.CloseOutputAsync(
                                            (WebSocketCloseStatus)PtyConstants.CloseCodeTakenOver,
                                            "TAKEN_OVER",
                                            serverCts.Token);
                                        break;
                                    }
                                }
                            }
                        }
                    }
                });
            }
        });

        try
        {
#pragma warning disable CS0618
            var proxyConfig = new ConnectionConfig(new ConnectionConfigOptions
            {
                ApiKey = "tenant-proxy-secret",
                UseServerProxy = true
            });
            var directConfig = new ConnectionConfig(new ConnectionConfigOptions
            {
                ApiKey = "tenant-proxy-secret",
                Headers = new Dictionary<string, string> { ["Open-Sandbox-Api-Key"] = "do-not-leak" },
                UseServerProxy = false
            });
#pragma warning restore CS0618

            using var dummyHttp = new HttpClient();
            var proxyHeaders = DefaultAdapterFactory.BuildDataPlaneHeaders(
                proxyConfig,
                new Dictionary<string, string> { ["X-EXECD-ACCESS-TOKEN"] = "execd-tok-proxy" });
            var proxyPty = new PtyAdapter(
                new HttpClientWrapper(dummyHttp, baseUrl, proxyHeaders, NullLogger.Instance),
                baseUrl,
                proxyHeaders,
                proxyConfig.UserAgent,
                TimeSpan.FromSeconds(5));

            await using (var conn = await proxyPty.ConnectAsync(
                "s1",
                new PtyConnectOptions
                {
                    Pty = false,
                    Since = 128,
                    Takeover = true,
                    Mode = PtySessionRole.Viewer
                }))
            {
                var f1 = (await conn.ReadFrameAsync()).Should().BeOfType<PtyOutputFrame>().Subject;
                f1.Channel.Should().Be(PtyOutputChannel.Replay);
                f1.Offset.Should().Be(128);
                f1.GetText().Should().Be("replayed-multi-fragment\n");

                var f2 = (PtyConnectedFrame)(await conn.ReadFrameAsync())!;
                f2.SessionId.Should().Be("s1");
                f2.Mode.Should().Be("pipe");
                f2.Role.Should().Be("viewer");

                await conn.SendStdinAsync("hello-cs\n");
                var f3 = (PtyOutputFrame)(await conn.ReadFrameAsync())!;
                f3.Channel.Should().Be(PtyOutputChannel.Stdout);
                f3.GetText().Should().Be("hello-cs\n");

                var f4 = (PtyOutputFrame)(await conn.ReadFrameAsync())!;
                f4.Channel.Should().Be(PtyOutputChannel.Stderr);
                f4.GetText().Should().Be("stderr-line\n");

                await conn.ResizeAsync(120, 40);
                var f5 = (PtyOutputFrame)(await conn.ReadFrameAsync())!;
                f5.GetText().Should().Be("win:120x40\n");

                await conn.PingAsync();
                var f6 = (PtyPongFrame)(await conn.ReadFrameAsync())!;
                f6.Timestamp.Should().Be(777);

                await conn.SendSignalAsync("SIGINT");
                var f7 = (PtyErrorFrame)(await conn.ReadFrameAsync())!;
                f7.Code.Should().Be("READ_ONLY");

                await conn.SendSignalAsync("SIGTERM");
                var f8 = (PtyExitFrame)(await conn.ReadFrameAsync())!;
                f8.ExitCode.Should().Be(0);

                (await conn.ReadFrameAsync()).Should().BeNull();
                conn.IsTakenOver.Should().BeFalse();
            }

            lock (handshakeLock)
            {
                var (pq, hdr) = handshakes[0];
                pq.Should().Contain("pty=0");
                pq.Should().Contain("since=128");
                pq.Should().Contain("takeover=1");
                pq.Should().Contain("mode=viewer");
                hdr["Sec-WebSocket-Protocol"].Should().Be(PtyConstants.WebSocketProtocol);
                hdr["OPEN-SANDBOX-API-KEY"].Should().Be("tenant-proxy-secret");
                hdr["X-EXECD-ACCESS-TOKEN"].Should().Be("execd-tok-proxy");
            }

            // Direct mode omits OPEN-SANDBOX-API-KEY and surfaces 4001 TAKEN_OVER
            var directHeaders = DefaultAdapterFactory.BuildDataPlaneHeaders(
                directConfig,
                new Dictionary<string, string>
                {
                    ["X-EXECD-ACCESS-TOKEN"] = "execd-tok-direct",
                    ["OPEN-SANDBOX-API-KEY"] = "endpoint-should-be-stripped"
                });
            var directPty = new PtyAdapter(
                new HttpClientWrapper(dummyHttp, baseUrl, directHeaders, NullLogger.Instance),
                baseUrl,
                directHeaders,
                directConfig.UserAgent,
                TimeSpan.FromSeconds(5));

            await using (var conn2 = await directPty.ConnectAsync("s1"))
            {
                await conn2.SendSignalAsync("SIGHUP");
                var frames = new List<PtyFrame>();
                await foreach (var f in conn2.ReadFramesAsync())
                {
                    frames.Add(f);
                }

                frames.Should().ContainSingle(f => f is PtyConnectedFrame);
                conn2.CloseCode.Should().Be(PtyConstants.CloseCodeTakenOver);
                conn2.CloseReason.Should().Be("TAKEN_OVER");
                conn2.IsTakenOver.Should().BeTrue();
            }

            lock (handshakeLock)
            {
                var (_, hdr) = handshakes[1];
                hdr.ContainsKey("OPEN-SANDBOX-API-KEY").Should().BeFalse();
                hdr["X-EXECD-ACCESS-TOKEN"].Should().Be("execd-tok-direct");
            }

            // Pre-upgrade 409 maps to SandboxApiException
            var connect409 = () => directPty.ConnectAsync("conflict");
            var ex409 = await connect409.Should().ThrowAsync<SandboxApiException>();
            ex409.Which.StatusCode.Should().Be(409);

            // Same-origin relative 302 redirect on WebSocket upgrade preserves credentials and succeeds!
            await using (var sameOriginConn = await proxyPty.ConnectAsync("same-origin-rel"))
            {
                var relReplay = (await sameOriginConn.ReadFrameAsync()).Should().BeOfType<PtyOutputFrame>().Subject;
                relReplay.Channel.Should().Be(PtyOutputChannel.Replay);
                await sameOriginConn.CloseAsync();
            }

            lock (handshakeLock)
            {
                var (_, relTargetHeaders) = handshakes[^1];
                relTargetHeaders["OPEN-SANDBOX-API-KEY"].Should().Be("tenant-proxy-secret");
                relTargetHeaders["X-EXECD-ACCESS-TOKEN"].Should().Be("execd-tok-proxy");
            }

            // Cross-origin 302 redirect on WebSocket upgrade must strip OPEN-SANDBOX-API-KEY and X-EXECD-ACCESS-TOKEN!
            var evilListener = new TcpListener(IPAddress.Loopback, 0);
            evilListener.Start();
            var evilPort = ((IPEndPoint)evilListener.LocalEndpoint).Port;
            Dictionary<string, string>? evilHeaders = null;
            var evilTask = Task.Run(async () =>
            {
                using var evilClient = await evilListener.AcceptTcpClientAsync(serverCts.Token);
                var evilStream = evilClient.GetStream();
                var (_, hdrs) = await ReadHttpUpgradeRequestAsync(evilStream);
                evilHeaders = hdrs;
                const string body = """{"code":"FORBIDDEN","message":"denied"}""";
                var resp =
                    $"HTTP/1.1 403 Forbidden\r\nContent-Type: application/json\r\nContent-Length: {Encoding.UTF8.GetByteCount(body)}\r\nConnection: close\r\n\r\n{body}";
                await evilStream.WriteAsync(Encoding.ASCII.GetBytes(resp), serverCts.Token);
                await evilStream.FlushAsync(serverCts.Token);
            });
            try
            {
                var redirConnect = () => proxyPty.ConnectAsync($"redir-{evilPort}");
                var exRedir = await redirConnect.Should().ThrowAsync<SandboxApiException>();
                exRedir.Which.StatusCode.Should().Be(403);
                await evilTask;
                evilHeaders.Should().NotBeNull();
                evilHeaders!.ContainsKey("OPEN-SANDBOX-API-KEY").Should().BeFalse();
                evilHeaders.ContainsKey("X-EXECD-ACCESS-TOKEN").Should().BeFalse();
            }
            finally
            {
                evilListener.Stop();
            }
        }
        finally
        {
            serverCts.Cancel();
            listener.Stop();
            await serverTask;
        }
    }

    [Fact]
    public async Task CustomAdapterFactory_OmittingPty_FallsBackToUnavailablePtyService()
    {
        var customFactory = new MinimalCustomAdapterFactory();
        await using var sbx = await Sandbox.ConnectAsync(new SandboxConnectOptions
        {
            SandboxId = "sbx-no-pty",
            ConnectionConfig = new ConnectionConfig(new ConnectionConfigOptions { Domain = "http://127.0.0.1:8080" }),
            AdapterFactory = customFactory,
            SkipHealthCheck = true
        });

        var act = () => sbx.Pty.CreateAsync();
        await act.Should().ThrowAsync<SandboxInternalException>()
            .WithMessage("*ExecdStack.Pty*");
    }

    private sealed class MinimalCustomAdapterFactory : IAdapterFactory
    {
        public LifecycleStack CreateLifecycleStack(CreateLifecycleStackOptions options) =>
            new() { Sandboxes = new FakeSandboxes() };

        public ExecdStack CreateExecdStack(CreateExecdStackOptions options) =>
            new()
            {
                Commands = null!,
                Files = null!,
                Health = null!,
                Metrics = null!,
                Isolation = null!
                // Intentionally omits Pty!
            };

        public EgressStack CreateEgressStack(CreateEgressStackOptions options) =>
            new() { Egress = null! };

        public NetworkPolicyStack CreateNetworkPolicyStack(CreateNetworkPolicyStackOptions options) =>
            new() { Egress = null! };

        private sealed class FakeSandboxes : ISandboxes
        {
            public Task<Endpoint> GetSandboxEndpointAsync(
                string sandboxId,
                int port,
                bool useServerProxy = false,
                CancellationToken cancellationToken = default) =>
                Task.FromResult(new Endpoint { EndpointAddress = "127.0.0.1:44772" });

            public Task<CreateSandboxResponse> CreateSandboxAsync(CreateSandboxRequest request, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<SandboxInfo> GetSandboxAsync(string sandboxId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<ListSandboxesResponse> ListSandboxesAsync(ListSandboxesParams? @params = null, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task DeleteSandboxAsync(string sandboxId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task PauseSandboxAsync(string sandboxId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task ResumeSandboxAsync(string sandboxId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<RenewSandboxExpirationResponse> RenewSandboxExpirationAsync(string sandboxId, RenewSandboxExpirationRequest request, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<Endpoint> GetSignedSandboxEndpointAsync(string sandboxId, int port, long expires, bool useServerProxy = false, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<SandboxInfo> PatchSandboxMetadataAsync(string sandboxId, IReadOnlyDictionary<string, string?> patch, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<SnapshotInfo> CreateSnapshotAsync(string sandboxId, CreateSnapshotRequest? request = null, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<SnapshotInfo> GetSnapshotAsync(string snapshotId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<ListSnapshotsResponse> ListSnapshotsAsync(ListSnapshotsParams? @params = null, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task DeleteSnapshotAsync(string snapshotId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<TemplateInfo> CreateTemplateAsync(CreateTemplateRequest request, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<TemplateInfo> GetTemplateAsync(string templateId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task<ListTemplatesResponse> ListTemplatesAsync(ListTemplatesParams? @params = null, CancellationToken cancellationToken = default) => throw new NotImplementedException();
            public Task DeleteTemplateAsync(string templateId, CancellationToken cancellationToken = default) => throw new NotImplementedException();
        }
    }

    private static async Task<(string PathAndQuery, Dictionary<string, string> Headers)> ReadHttpUpgradeRequestAsync(Stream stream)
    {
        var bytes = new List<byte>();
        var one = new byte[1];
        while (true)
        {
            var n = await stream.ReadAsync(one.AsMemory(0, 1));
            if (n == 0)
            {
                break;
            }

            bytes.Add(one[0]);
            var count = bytes.Count;
            if (count >= 4 &&
                bytes[count - 4] == (byte)'\r' &&
                bytes[count - 3] == (byte)'\n' &&
                bytes[count - 2] == (byte)'\r' &&
                bytes[count - 1] == (byte)'\n')
            {
                break;
            }
        }

        var raw = Encoding.ASCII.GetString(bytes.ToArray());
        var lines = raw.Split(new[] { "\r\n" }, StringSplitOptions.RemoveEmptyEntries);
        var requestLineParts = lines[0].Split(' ');
        var pathAndQuery = requestLineParts.Length >= 2 ? requestLineParts[1] : "/";
        var headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        for (var i = 1; i < lines.Length; i++)
        {
            var idx = lines[i].IndexOf(':');
            if (idx > 0)
            {
                headers[lines[i][..idx].Trim()] = lines[i][(idx + 1)..].Trim();
            }
        }

        return (pathAndQuery, headers);
    }
}
