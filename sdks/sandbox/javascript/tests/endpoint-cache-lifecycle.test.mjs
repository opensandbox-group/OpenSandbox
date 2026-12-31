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

import assert from "node:assert/strict";
import test from "node:test";

import { ConnectionConfig, Sandbox, SandboxApiException } from "../dist/index.js";
import { SandboxesAdapter } from "../dist/internal.js";

function endpointOk(port) {
  return {
    data: { endpoint: `old:${port}`, headers: {} },
    response: new Response(null, { status: 200 }),
  };
}

function endpointGone() {
  const body = JSON.stringify({ code: "SANDBOX_GONE", message: "sandbox was removed" });
  return {
    error: { code: "SANDBOX_GONE", message: "sandbox was removed" },
    response: new Response(body, {
      status: 404,
      headers: { "Content-Type": "application/json" },
    }),
  };
}

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function connectSandbox(client) {
  const sandboxes = new SandboxesAdapter(client);
  const adapterFactory = {
    createLifecycleStack: () => ({ sandboxes }),
    createExecdStack: () => ({
      commands: {},
      files: {},
      health: { async ping() { return true; } },
      metrics: {},
    }),
    createEgressStack: () => ({
      egress: {
        async getPolicy() { return { defaultAction: "deny", egress: [] }; },
        async patchRules() {},
      },
    }),
  };
  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
    disableMetrics: true,
  });
  const sandbox = await Sandbox.connect({
    sandboxId: "sb",
    connectionConfig,
    adapterFactory,
    skipHealthCheck: true,
  });
  return { sandbox, sandboxes };
}

for (const action of ["pause", "kill"]) {
  test(`${action} clears an endpoint fetched while the lifecycle request is in flight`, async () => {
    let sandbox;
    let accepted = false;
    const gets = [];
    let lifecycleCalls = 0;

    async function handleLifecycle() {
      lifecycleCalls++;
      const during = await sandbox.getEndpoint(8080);
      assert.equal(during.endpoint, "old:8080");
      accepted = true;
      return {
        response: new Response(null, { status: action === "pause" ? 202 : 204 }),
      };
    }

    const client = {
      async GET(_path, options) {
        const port = options.params.path.port;
        gets.push(port);
        return accepted ? endpointGone() : endpointOk(port);
      },
      async POST() {
        return handleLifecycle();
      },
      async DELETE() {
        return handleLifecycle();
      },
    };

    const connected = await connectSandbox(client);
    sandbox = connected.sandbox;
    try {
      assert.equal((await sandbox.getEndpoint(8080)).endpoint, "old:8080");
      gets.length = 0;

      await sandbox[action]();

      assert.equal(lifecycleCalls, 1);
      await assert.rejects(
        sandbox.getEndpoint(8080),
        (error) => error instanceof SandboxApiException && error.statusCode === 404,
      );
      assert.deepEqual(gets, [8080, 8080]);
    } finally {
      await sandbox.close();
    }
  });

  test(`${action} fences an endpoint lookup that resolves after the lifecycle request`, async () => {
    let sandbox;
    let accepted = false;
    let blockLookup = false;
    let inFlightLookup;
    const lookupStarted = deferred();
    const releaseLookup = deferred();
    let lifecycleCalls = 0;

    async function handleLifecycle() {
      lifecycleCalls++;
      blockLookup = true;
      inFlightLookup = sandbox.getEndpoint(8080);
      await lookupStarted.promise;
      accepted = true;
      return {
        response: new Response(null, { status: action === "pause" ? 202 : 204 }),
      };
    }

    const client = {
      async GET(_path, options) {
        const port = options.params.path.port;
        const result = accepted ? endpointGone() : endpointOk(port);
        if (blockLookup && port === 8080) {
          blockLookup = false;
          lookupStarted.resolve();
          await releaseLookup.promise;
        }
        return result;
      },
      async POST() {
        return handleLifecycle();
      },
      async DELETE() {
        return handleLifecycle();
      },
    };

    const connected = await connectSandbox(client);
    sandbox = connected.sandbox;
    try {
      assert.equal((await sandbox.getEndpoint(8080)).endpoint, "old:8080");

      const lifecycle = sandbox[action]();
      await lookupStarted.promise;
      await lifecycle;

      releaseLookup.resolve();
      assert.equal((await inFlightLookup).endpoint, "old:8080");
      assert.equal(lifecycleCalls, 1);
      await assert.rejects(
        sandbox.getEndpoint(8080),
        (error) => error instanceof SandboxApiException && error.statusCode === 404,
      );
    } finally {
      await sandbox.close();
    }
  });
}
