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

using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Services;

namespace OpenSandbox.Adapters;

/// <summary>
/// Adapter for the execd health service.
/// </summary>
internal sealed class HealthAdapter : IExecdHealth
{
    /// <summary>
    /// Caps each ping so a health connection that is accepted but never answered cannot use up
    /// the whole readiness budget. The request timeout still applies, so the shorter of the two
    /// ends a stalled ping.
    /// </summary>
    internal static readonly TimeSpan DefaultPingTimeout = TimeSpan.FromSeconds(5);

    private readonly HttpClientWrapper _client;

    public HealthAdapter(HttpClientWrapper client)
        : this(client, DefaultPingTimeout)
    {
    }

    internal HealthAdapter(HttpClientWrapper client, TimeSpan pingTimeout)
    {
        _client = client ?? throw new ArgumentNullException(nameof(client));
        PingTimeout = pingTimeout;
    }

    internal TimeSpan PingTimeout { get; }

    public async Task<bool> PingAsync(CancellationToken cancellationToken = default)
    {
        using var deadline = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        deadline.CancelAfter(PingTimeout);
        try
        {
            await _client.GetAsync("/ping", cancellationToken: deadline.Token).ConfigureAwait(false);
            return true;
        }
        catch (SandboxApiException ex) when (ReadinessBudget.IsReadinessAuthError(ex))
        {
            throw;
        }
        catch
        {
            return false;
        }
    }
}
