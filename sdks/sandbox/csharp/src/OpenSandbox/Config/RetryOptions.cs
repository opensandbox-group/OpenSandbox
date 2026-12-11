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

namespace OpenSandbox.Config;

public enum RetryJitter
{
    None,
    Full,
    Decorrelated
}

/// <summary>Transport retry policy. Status retries for POST and PATCH are opt-in.</summary>
public sealed class RetryOptions
{
    public int MaxRetries { get; init; } = 3;
    public TimeSpan InitialBackoff { get; init; } = TimeSpan.FromMilliseconds(500);
    public TimeSpan MaxBackoff { get; init; } = TimeSpan.FromSeconds(30);
    public double BackoffMultiplier { get; init; } = 2;
    public RetryJitter Jitter { get; init; } = RetryJitter.Decorrelated;
    public IReadOnlyCollection<int> RetryableStatusCodesIdempotent { get; init; } =
        Array.AsReadOnly(new[] { 408, 425, 429, 500, 502, 503, 504 });
    public IReadOnlyCollection<int> RetryableStatusCodesNonIdempotent { get; init; } = Array.Empty<int>();
    /// <summary>Timeout for one attempt; null uses the connection request timeout for ordinary HTTP calls.</summary>
    public TimeSpan? PerAttemptTimeout { get; init; }
    public TimeSpan? OverallDeadline { get; init; }
    public Action<RetryEvent>? OnRetry { get; init; }

    public static RetryOptions Disabled() => new() { MaxRetries = 0 };

    internal RetryOptions Snapshot()
    {
        var timerMax = TimeSpan.FromMilliseconds(int.MaxValue);
        if (MaxRetries < 0 || InitialBackoff < TimeSpan.Zero || MaxBackoff < InitialBackoff || MaxBackoff > timerMax ||
            double.IsNaN(BackoffMultiplier) || double.IsInfinity(BackoffMultiplier) || BackoffMultiplier < 1 ||
            !Enum.IsDefined(typeof(RetryJitter), Jitter) ||
            (PerAttemptTimeout is { } attempt && (attempt <= TimeSpan.Zero || attempt > timerMax)) ||
            (OverallDeadline is { } deadline && (deadline <= TimeSpan.Zero || deadline > timerMax)))
        {
            throw new ArgumentException("Invalid transport retry policy.");
        }

        return new RetryOptions
        {
            MaxRetries = MaxRetries,
            InitialBackoff = InitialBackoff,
            MaxBackoff = MaxBackoff,
            BackoffMultiplier = BackoffMultiplier,
            Jitter = Jitter,
            RetryableStatusCodesIdempotent = Array.AsReadOnly(RetryableStatusCodesIdempotent.ToArray()),
            RetryableStatusCodesNonIdempotent = Array.AsReadOnly(RetryableStatusCodesNonIdempotent.ToArray()),
            PerAttemptTimeout = PerAttemptTimeout,
            OverallDeadline = OverallDeadline,
            OnRetry = OnRetry
        };
    }
}

/// <summary>A scheduled retry. Attempt is the number of the upcoming attempt; the first retry is attempt two.</summary>
public sealed record RetryEvent(
    int Attempt, int RetriesUsed, string Method, Uri? Url, string Cause,
    int? StatusCode, TimeSpan Backoff, string? RequestId, Exception? Exception);
