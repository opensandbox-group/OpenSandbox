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

import assert from 'node:assert/strict';
import test from 'node:test';

import { ApiError } from '../src/api/client.ts';
import {
  MAX_CONSECUTIVE_POLL_FAILURES,
  isRetryablePollError,
  shouldRetryPoll,
} from '../src/utils/pollRetry.ts';

test('network and transient server failures are retried', () => {
  assert.equal(isRetryablePollError(new TypeError('Failed to fetch')), true);
  for (const status of [408, 429, 500, 502, 503, 504]) {
    assert.equal(
      isRetryablePollError(new ApiError('ERROR', 'temporary failure', status)),
      true,
      `status ${status}`,
    );
    assert.equal(
      shouldRetryPoll(new ApiError('ERROR', 'temporary failure', status), 1),
      true,
      `status ${status}`,
    );
  }
});

test('non-retryable client errors stop polling', () => {
  for (const status of [400, 401, 403, 404]) {
    const error = new ApiError('ERROR', 'permanent failure', status);
    assert.equal(isRetryablePollError(error), false, `status ${status}`);
    assert.equal(shouldRetryPoll(error, 1), false, `status ${status}`);
  }
});

test('non-HTTP failures stop after the consecutive failure cap', () => {
  const error = new TypeError('unexpected runtime error');
  assert.equal(shouldRetryPoll(error, 1), true);
  assert.equal(shouldRetryPoll(error, MAX_CONSECUTIVE_POLL_FAILURES - 1), true);
  assert.equal(shouldRetryPoll(error, MAX_CONSECUTIVE_POLL_FAILURES), false);
});
