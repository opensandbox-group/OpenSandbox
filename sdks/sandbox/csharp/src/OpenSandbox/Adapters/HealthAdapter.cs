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

using OpenSandbox.Internal;
using OpenSandbox.Services;

namespace OpenSandbox.Adapters;

/// <summary>
/// Adapter for the execd health service.
/// </summary>
internal sealed class HealthAdapter : IExecdHealth
{
    private readonly HttpClientWrapper _client;

    public HealthAdapter(HttpClientWrapper client)
    {
        _client = client ?? throw new ArgumentNullException(nameof(client));
    }

    public async Task<bool> PingAsync(CancellationToken cancellationToken = default)
    {
        // Cap each health ping at 5 seconds (#2945): a stalled connection is
        // accepted but never answered fails here, and the readiness loop
        // retries while budget remains, instead of one probe holding the
        // whole ReadyTimeoutSeconds budget. Mirrors the Python (d8640951f),
        // JavaScript (#3189) and Kotlin (#3254) SDKs.
        using var pingCts = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        pingCts.CancelAfter(HealthPingTimeout);
        try
        {
            await _client.GetAsync("/ping", cancellationToken: pingCts.Token).ConfigureAwait(false);
            return true;
        }
        catch
        {
            return false;
        }
    }

    internal static readonly TimeSpan HealthPingTimeout = TimeSpan.FromSeconds(5);
}
