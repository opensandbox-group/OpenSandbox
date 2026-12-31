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

import {
  ApiError,
  authApi,
  sandboxApi,
  setUnauthorizedHandler,
} from '../src/api/client.ts';

async function withMockFetch(
  handler: typeof globalThis.fetch,
  fn: () => Promise<void>,
): Promise<void> {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = handler;
  try {
    await fn();
  } finally {
    globalThis.fetch = originalFetch;
    setUnauthorizedHandler(() => {});
  }
}

test('tenant login 401 preserves BFF error details without invoking unauthorized handler', async () => {
  let unauthorizedCalls = 0;
  setUnauthorizedHandler(() => {
    unauthorizedCalls += 1;
  });

  await withMockFetch(
    async () =>
      new Response(
        JSON.stringify({
          detail: { code: 'INVALID_API_KEY', message: 'Invalid tenant API key' },
        }),
        { status: 401, statusText: 'Unauthorized' },
      ),
    async () => {
      await assert.rejects(
        () => authApi.loginTenant('bad-key'),
        (err: unknown) => {
          assert.ok(err instanceof ApiError);
          assert.equal(err.status, 401);
          assert.equal(err.code, 'INVALID_API_KEY');
          assert.equal(err.message, 'Invalid tenant API key');
          return true;
        },
      );
    },
  );

  assert.equal(unauthorizedCalls, 0);
});

test('admin login 401 preserves BFF error details without invoking unauthorized handler', async () => {
  let unauthorizedCalls = 0;
  setUnauthorizedHandler(() => {
    unauthorizedCalls += 1;
  });

  await withMockFetch(
    async () =>
      new Response(
        JSON.stringify({
          detail: { code: 'INVALID_ADMIN_TOKEN', message: 'Invalid admin token' },
        }),
        { status: 401, statusText: 'Unauthorized' },
      ),
    async () => {
      await assert.rejects(
        () => authApi.loginAdmin('bad-token'),
        (err: unknown) => {
          assert.ok(err instanceof ApiError);
          assert.equal(err.status, 401);
          assert.equal(err.code, 'INVALID_ADMIN_TOKEN');
          assert.equal(err.message, 'Invalid admin token');
          return true;
        },
      );
    },
  );

  assert.equal(unauthorizedCalls, 0);
});

test('authenticated endpoint 401 still triggers unauthorized handler', async () => {
  let unauthorizedCalls = 0;
  setUnauthorizedHandler(() => {
    unauthorizedCalls += 1;
  });

  await withMockFetch(
    async () =>
      new Response(
        JSON.stringify({
          detail: { code: 'UNAUTHORIZED', message: 'Invalid or expired session' },
        }),
        { status: 401, statusText: 'Unauthorized' },
      ),
    async () => {
      await assert.rejects(
        () => sandboxApi.list({}),
        (err: unknown) => {
          assert.ok(err instanceof ApiError);
          assert.equal(err.status, 401);
          assert.equal(err.code, 'UNAUTHORIZED');
          assert.equal(err.message, 'Session required');
          return true;
        },
      );
    },
  );

  assert.equal(unauthorizedCalls, 1);
});
