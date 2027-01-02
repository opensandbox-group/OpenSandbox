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

// Retries keep this cadence and intentionally ignore Retry-After.
export const POLL_INTERVAL_MS = 3000;
export const MAX_CONSECUTIVE_POLL_FAILURES = 10;

function errorStatus(error: unknown): number | null {
  if (typeof error !== 'object' || error === null) return null;
  const status = (error as { status?: unknown }).status;
  return typeof status === 'number' ? status : null;
}

/** Network failures and transient server/rate-limit responses may succeed on a later poll. */
export function isRetryablePollError(error: unknown): boolean {
  const status = errorStatus(error);
  if (status === null) return true;
  return status === 408 || status === 429 || status >= 500;
}

/**
 * Whether a failed poll should be retried. Non-HTTP failures also retry, but only up
 * to MAX_CONSECUTIVE_POLL_FAILURES, so an unexpected exception is not swallowed forever.
 * `consecutiveFailures` includes the failure being classified.
 */
export function shouldRetryPoll(error: unknown, consecutiveFailures: number): boolean {
  if (!isRetryablePollError(error)) return false;
  return consecutiveFailures < MAX_CONSECUTIVE_POLL_FAILURES;
}
