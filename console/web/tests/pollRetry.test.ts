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

import { ApiError, isRetryablePollError } from '../src/api/client.ts';

test('network and transient server failures are retried', () => {
  assert.equal(isRetryablePollError(new TypeError('Failed to fetch')), true);
  for (const status of [408, 429, 500, 502, 503, 504]) {
    assert.equal(
      isRetryablePollError(new ApiError('ERROR', 'temporary failure', status)),
      true,
      `status ${status}`,
    );
  }
});

test('non-retryable client errors stop polling', () => {
  for (const status of [400, 401, 403, 404]) {
    assert.equal(
      isRetryablePollError(new ApiError('ERROR', 'permanent failure', status)),
      false,
      `status ${status}`,
    );
  }
});
