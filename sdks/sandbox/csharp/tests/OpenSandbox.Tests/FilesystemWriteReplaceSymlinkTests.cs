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
using OpenSandbox.Adapters;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using Xunit;

namespace OpenSandbox.Tests;

public class FilesystemWriteReplaceSymlinkTests
{
    // An isolated session's files are this adapter on the session's base URL.
    [Theory]
    [InlineData("http://localhost:8080")]
    [InlineData("http://localhost:8080/v1/isolated/session/s-1")]
    public async Task WriteFilesAsync_ShouldSendReplaceSymlinkOnlyWhenSet(string baseUrl)
    {
        var handler = new MetadataCaptureHandler();
        using var client = new HttpClient(handler);
        var adapter = new FilesystemAdapter(new HttpClientWrapper(client, baseUrl), baseUrl, new Dictionary<string, string>());

        await adapter.WriteFilesAsync(new[]
        {
            new WriteEntry { Path = "/workspace/link", Data = "a", ReplaceSymlink = true },
            new WriteEntry { Path = "/workspace/b.txt", Data = "b" },
        });

        handler.Path.Should().Be(new Uri(baseUrl).AbsolutePath.TrimEnd('/') + "/files/upload");
        handler.Metadata.Should().HaveCount(2);
        handler.Metadata[0].GetProperty("replace_symlink").GetBoolean().Should().BeTrue();
        handler.Metadata[1].TryGetProperty("replace_symlink", out _).Should().BeFalse();
    }

    private sealed class MetadataCaptureHandler : HttpMessageHandler
    {
        public string? Path { get; private set; }

        public List<JsonElement> Metadata { get; } = new();

        protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            Path = request.RequestUri!.AbsolutePath;
            foreach (var part in (MultipartFormDataContent)request.Content!)
            {
                if (part.Headers.ContentDisposition?.Name?.Trim('"') == "metadata")
                {
                    using var document = JsonDocument.Parse(await part.ReadAsStringAsync(cancellationToken));
                    Metadata.Add(document.RootElement.Clone());
                }
            }

            return new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent("{}", Encoding.UTF8, "application/json"),
            };
        }
    }
}
