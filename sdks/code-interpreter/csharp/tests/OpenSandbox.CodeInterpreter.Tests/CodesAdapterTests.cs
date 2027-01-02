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
using System.Net.Http.Headers;
using System.Text;
using OpenSandbox.CodeInterpreter.Adapters;
using OpenSandbox.CodeInterpreter.Models;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using Microsoft.Extensions.Logging;
using Microsoft.Extensions.Logging.Abstractions;
using Xunit;

namespace OpenSandbox.CodeInterpreter.Tests;

public class CodesAdapterTests
{
    [Theory]
    [InlineData(HttpStatusCode.Unauthorized, 401)]
    [InlineData(HttpStatusCode.Forbidden, 403)]
    public async Task PingAsync_RethrowsReadinessAuthErrors(HttpStatusCode statusCode, int expectedStatus)
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(statusCode)
            {
                Content = new StringContent(
                    "{\"code\":\"UNAUTHORIZED\",\"message\":\"denied\"}",
                    Encoding.UTF8,
                    "application/json")
            })),
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        var ex = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.PingAsync());

        Assert.Equal(expectedStatus, ex.StatusCode);
    }

    [Fact]
    public async Task PingAsync_ReturnsFalseOnNonAuthHttpError()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.ServiceUnavailable))),
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        Assert.False(await adapter.PingAsync());
    }

    [Fact]
    public async Task ListContextsAsync_ThrowsOnEmptyLanguage()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        await Assert.ThrowsAsync<InvalidArgumentException>(() => adapter.ListContextsAsync(" "));
    }

    [Fact]
    public async Task ListContextsAsync_SendsLanguageQuery()
    {
        var httpHandler = new StubHttpMessageHandler((request, _) =>
        {
            var body = "[{\"id\":\"ctx-1\",\"language\":\"python\"}]";
            var response = new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(body, Encoding.UTF8, "application/json")
            };
            return Task.FromResult(response);
        });

        var adapter = CreateAdapter(
            httpHandler,
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        var contexts = await adapter.ListContextsAsync("python");

        Assert.Single(contexts);
        Assert.Equal("python", contexts[0].Language);
        Assert.Contains(httpHandler.RequestUris, uri => uri.Contains("/code/contexts?language=python", StringComparison.Ordinal));
    }

    [Fact]
    public async Task RunStreamAsync_ThrowsOnEmptyCode()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        var request = new RunCodeRequest
        {
            Code = "   ",
            Context = new CodeContext { Language = SupportedLanguage.Python }
        };

        await Assert.ThrowsAsync<InvalidArgumentException>(() => DrainAsync(adapter.RunStreamAsync(request)));
    }

    [Fact]
    public async Task RunStreamAsync_ParsesSseEvent()
    {
        var sseHandler = new StubHttpMessageHandler((request, _) =>
        {
            var response = new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(
                    "data: {\"type\":\"stdout\",\"text\":\"hello\",\"timestamp\":1}\n\n",
                    Encoding.UTF8,
                    "text/event-stream")
            };
            return Task.FromResult(response);
        });

        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            sseHandler);

        var request = new RunCodeRequest
        {
            Code = "print('hello')",
            Context = new CodeContext { Language = SupportedLanguage.Python }
        };

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in adapter.RunStreamAsync(request))
        {
            events.Add(ev);
        }

        Assert.Single(events);
        Assert.Equal(ServerStreamEventTypes.Stdout, events[0].Type);
        Assert.Equal("hello", events[0].Text);
        Assert.Contains(sseHandler.AcceptHeaders, value => value.Contains("text/event-stream", StringComparison.OrdinalIgnoreCase));
    }

    [Fact]
    public async Task InterruptAsync_SendsExecutionIdAsQueryParameter()
    {
        var httpHandler = new StubHttpMessageHandler((request, _) =>
            Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)));

        var adapter = CreateAdapter(
            httpHandler,
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        await adapter.InterruptAsync("exec-123");

        Assert.Contains(httpHandler.RequestUris, uri => uri.Contains("/code?id=exec-123", StringComparison.Ordinal));
    }

    [Fact]
    public async Task RunAsync_AcceptsMatchingContextAndLanguage()
    {
        var sseHandler = CompletingSseHandler();

        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            sseHandler);

        var execution = await adapter.RunAsync("print('hello')", new RunCodeOptions
        {
            Context = new CodeContext { Id = "ctx-1", Language = SupportedLanguage.Python },
            Language = SupportedLanguage.Python,
        });

        // Regression: a matching pair used to be rejected as "both provided".
        Assert.Equal(0, execution.ExitCode);
        Assert.Contains(
            sseHandler.RequestBodies,
            body => body.Contains("\"id\":\"ctx-1\"", StringComparison.Ordinal));
    }

    [Fact]
    public async Task RunAsync_OmitsDefaultCancelOnDisconnectAndSendsOptIn()
    {
        foreach (var (options, expectFlag) in new (RunCodeOptions?, bool)[]
        {
            (null, false),
            (new RunCodeOptions { CancelOnDisconnect = false }, false),
            (new RunCodeOptions { CancelOnDisconnect = true }, true),
        })
        {
            var sseHandler = CompletingSseHandler();
            var adapter = CreateAdapter(
                new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
                sseHandler);

            await adapter.RunAsync("print('hello')", options);

            Assert.Single(sseHandler.RequestBodies);
            if (expectFlag)
            {
                Assert.Contains("\"cancel_on_disconnect\":true", sseHandler.RequestBodies[0], StringComparison.Ordinal);
            }
            else
            {
                Assert.DoesNotContain("cancel_on_disconnect", sseHandler.RequestBodies[0], StringComparison.Ordinal);
            }
        }
    }

    [Fact]
    public async Task RunAsync_ThrowsOnLanguageMismatch()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))));

        await Assert.ThrowsAsync<InvalidArgumentException>(() => adapter.RunAsync("print('hello')", new RunCodeOptions
        {
            Context = new CodeContext { Language = SupportedLanguage.Python },
            Language = SupportedLanguage.Go,
        }));
    }

    [Fact]
    public async Task RunAsync_SetsExitCodeZeroOnComplete()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            CompletingSseHandler());

        var execution = await adapter.RunAsync("print('hello')");

        Assert.Null(execution.Error);
        Assert.NotNull(execution.Complete);
        Assert.Equal(0, execution.ExitCode);
    }

    [Fact]
    public async Task RunAsync_InfersExitCodeFromNumericErrorValue()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            ErrorSseHandler(evalue: "42"));

        var execution = await adapter.RunAsync("import sys; sys.exit(42)");

        Assert.NotNull(execution.Error);
        Assert.Equal(42, execution.ExitCode);
    }

    [Fact]
    public async Task RunAsync_KeepsExitCodeNullForNonNumericErrorValue()
    {
        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            ErrorSseHandler(evalue: "division by zero"));

        var execution = await adapter.RunAsync("1 / 0");

        Assert.NotNull(execution.Error);
        Assert.Null(execution.ExitCode);
    }

    [Fact]
    public async Task RunStreamAsync_RetriesMarkedWake503ButNotBare503()
    {
        var attempts = 0;
        var sseHandler = new StubHttpMessageHandler((_, _) =>
        {
            attempts++;
            if (attempts == 1)
            {
                var wake503 = new HttpResponseMessage(HttpStatusCode.ServiceUnavailable);
                wake503.Headers.TryAddWithoutValidation("OpenSandbox-Wake", "expired");
                wake503.Headers.TryAddWithoutValidation("Retry-After", "0");
                wake503.Content = new StringContent("{}", Encoding.UTF8, "application/json");
                return Task.FromResult(wake503);
            }

            if (attempts == 2)
            {
                return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(
                        "data: {\"type\":\"stdout\",\"text\":\"woke\",\"timestamp\":1}\n\n" +
                        "data: {\"type\":\"execution_complete\",\"timestamp\":2,\"execution_time\":1}\n\n",
                        Encoding.UTF8,
                        "text/event-stream")
                });
            }

            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.ServiceUnavailable)
            {
                Content = new StringContent("{\"message\":\"bare 503\"}", Encoding.UTF8, "application/json")
            });
        });

        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            sseHandler);

        var execution = await adapter.RunAsync("print('woke')");
        Assert.Equal(0, execution.ExitCode);
        Assert.Equal(2, attempts);

        await Assert.ThrowsAsync<SandboxApiException>(() => adapter.RunAsync("print('bare')"));
        Assert.Equal(3, attempts);
    }

    [Fact]
    public async Task RedirectDowngrade_RefusesCreateRunAndDeleteWithoutFollowing()
    {
        var httpCalls = 0;
        var httpHandler = new StubHttpMessageHandler((request, _) =>
        {
            httpCalls++;
            var status = request.Method == HttpMethod.Delete
                ? HttpStatusCode.SeeOther
                : HttpStatusCode.Found;
            var response = new HttpResponseMessage(status)
            {
                Headers = { Location = new Uri("http://other.example/final") }
            };
            return Task.FromResult(response);
        });

        var sseCalls = 0;
        var sseHandler = new StubHttpMessageHandler((_, _) =>
        {
            sseCalls++;
            var response = new HttpResponseMessage(HttpStatusCode.Found)
            {
                Headers = { Location = new Uri("http://other.example/final") }
            };
            return Task.FromResult(response);
        });

        var adapter = CreateAdapter(
            new ProtectedRedirectHandler(httpHandler),
            new ProtectedRedirectHandler(sseHandler));

        var createEx = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.CreateContextAsync("python"));
        Assert.Equal(302, createEx.StatusCode);
        Assert.Equal(1, httpCalls);

        var deleteEx = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.DeleteContextAsync("ctx-1"));
        Assert.Equal(303, deleteEx.StatusCode);
        Assert.Equal(2, httpCalls);

        var runEx = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.RunAsync("print('hello')"));
        Assert.Equal(302, runEx.StatusCode);
        Assert.Equal(1, sseCalls);
    }

    private static StubHttpMessageHandler CompletingSseHandler()
    {
        return new StubHttpMessageHandler((_, _) =>
        {
            var response = new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(
                    "data: {\"type\":\"stdout\",\"text\":\"hello\",\"timestamp\":1}\n\n" +
                    "data: {\"type\":\"execution_complete\",\"timestamp\":2,\"execution_time\":3}\n\n",
                    Encoding.UTF8,
                    "text/event-stream")
            };
            return Task.FromResult(response);
        });
    }

    private static StubHttpMessageHandler ErrorSseHandler(string evalue)
    {
        return new StubHttpMessageHandler((_, _) =>
        {
            var response = new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(
                    "data: {\"type\":\"error\",\"timestamp\":1," +
                    "\"error\":{\"ename\":\"SystemExit\",\"evalue\":\"" + evalue + "\",\"traceback\":[]}}\n\n",
                    Encoding.UTF8,
                    "text/event-stream")
            };
            return Task.FromResult(response);
        });
    }

    [Theory]
    [InlineData("", new string[0])]
    [InlineData("data: {\"type\":\"init\",\"text\":\"exec-cut\",\"timestamp\":1}\n\n", new string[0])]
    [InlineData("data: {\"type\":\"init\",\"text\":\"exec-cut\",\"timestamp\":1}\n\ndata: {\"type\":\"stdout\",\"text\":\"step 1\\n\",\"timestamp\":2}\n\n", new[] { "step 1\n" })]
    public async Task RunAsync_RejectsStreamWithoutTerminalEvent(string sseBody, string[] expectedStdout)
    {
        var seenStdout = new List<string>();
        var sseHandler = new StubHttpMessageHandler((_, _) =>
        {
            var response = new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(sseBody, Encoding.UTF8, "text/event-stream")
            };
            return Task.FromResult(response);
        });

        var adapter = CreateAdapter(
            new StubHttpMessageHandler((_, _) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK))),
            sseHandler);

        var ex = await Assert.ThrowsAsync<SandboxException>(() => adapter.RunAsync(
            "long_job()",
            new RunCodeOptions
            {
                Handlers = new ExecutionHandlers
                {
                    OnStdout = msg =>
                    {
                        seenStdout.Add(msg.Text);
                        return Task.CompletedTask;
                    }
                }
            }));

        Assert.Equal(SandboxErrorCodes.CommandStreamIncomplete, ex.Error.Code);
        Assert.Equal(expectedStdout, seenStdout);
    }

    private static async Task DrainAsync<T>(IAsyncEnumerable<T> source)
    {
        await foreach (var _ in source)
        {
        }
    }

    private static CodesAdapter CreateAdapter(HttpMessageHandler httpHandler, HttpMessageHandler sseHandler)
    {
        var baseUrl = "http://execd.local";
        var headers = new Dictionary<string, string> { ["X-Test"] = "true" };
        var client = new HttpClientWrapper(new HttpClient(httpHandler), baseUrl, headers);
        var sseHttpClient = new HttpClient(sseHandler);
        var logger = NullLoggerFactory.Instance.CreateLogger("CodesAdapterTests");
        return new CodesAdapter(client, sseHttpClient, baseUrl, headers, logger);
    }

    private sealed class StubHttpMessageHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, CancellationToken, Task<HttpResponseMessage>> _handler;

        public StubHttpMessageHandler(Func<HttpRequestMessage, CancellationToken, Task<HttpResponseMessage>> handler)
        {
            _handler = handler;
        }

        public List<string> RequestUris { get; } = new();
        public List<string> AcceptHeaders { get; } = new();
        public List<string> RequestBodies { get; } = new();

        protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            RequestUris.Add(request.RequestUri?.ToString() ?? string.Empty);
            AcceptHeaders.Add(string.Join(",", request.Headers.Accept.Select(MediaTypeToString)));
            if (request.Content != null)
            {
                RequestBodies.Add(await request.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false));
            }
            return await _handler(request, cancellationToken).ConfigureAwait(false);
        }

        private static string MediaTypeToString(MediaTypeWithQualityHeaderValue value)
        {
            return value.MediaType ?? string.Empty;
        }
    }
}
