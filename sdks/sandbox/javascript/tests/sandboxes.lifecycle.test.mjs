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

import createClient from "openapi-fetch";

import { SandboxApiException } from "../dist/index.js";
import { createLifecycleClient, SandboxesAdapter } from "../dist/internal.js";

test("Pause sends the optional optimize body through the lifecycle client", async () => {
  const requests = [];
  const baseUrl = "http://sandbox.test/v1";
  const client = createLifecycleClient({
    baseUrl,
    fetch: async (request) => {
      requests.push({
        method: request.method,
        url: request.url,
        body: await request.text(),
      });
      return new Response(null, { status: 202, headers: { "Content-Length": "0" } });
    },
  });
  const params = { path: { sandboxId: "sandbox-1" } };

  for (const options of [
    { params },
    { params, body: {} },
    { params, body: { optimize: true } },
    { params, body: { optimize: false } },
    { params, body: { optimize: null } },
  ]) {
    const { response } = await client.POST("/sandboxes/{sandboxId}/pause", options);
    assert.equal(response.status, 202);
  }

  assert.equal(requests.length, 5);
  assert.deepEqual(
    requests.map(({ body }) => body),
    ["", "{}", '{"optimize":true}', '{"optimize":false}', '{"optimize":null}'],
  );
  for (const { method, url } of requests) {
    assert.equal(method, "POST");
    assert.equal(url, `${baseUrl}/sandboxes/sandbox-1/pause`);
  }
});

test("Pause adapter omits body by default and sends optimize only when true", async () => {
  const requests = [];
  const adapter = new SandboxesAdapter(createLifecycleClient({
    baseUrl: "http://sandbox.test/v1",
    fetch: async (request) => {
      requests.push(await request.text());
      return new Response(null, { status: 202, headers: { "Content-Length": "0" } });
    },
  }));
  await adapter.pauseSandbox("sandbox-1");
  await adapter.pauseSandbox("sandbox-1", {});
  await adapter.pauseSandbox("sandbox-1", { optimize: false });
  await adapter.pauseSandbox("sandbox-1", { optimize: true });
  for (const invalidOpts of [null, true, false, "true", 1, []]) {
    await assert.rejects(adapter.pauseSandbox("sandbox-1", invalidOpts), TypeError);
  }
  for (const invalid of ["true", 1, null]) {
    await assert.rejects(adapter.pauseSandbox("sandbox-1", { optimize: invalid }), TypeError);
  }
  assert.deepEqual(requests, ["", "", "", '{"optimize":true}']);
});

test("Resume sends the optional timeout body through the lifecycle client", async () => {
  const requests = [];
  const baseUrl = "http://sandbox.test/v1";
  const client = createLifecycleClient({
    baseUrl,
    fetch: async (request) => {
      requests.push({
        method: request.method,
        url: request.url,
        body: await request.text(),
      });
      return new Response(null, { status: 202, headers: { "Content-Length": "0" } });
    },
  });
  const params = { path: { sandboxId: "sandbox-1" } };

  for (const options of [
    { params },
    { params, body: {} },
    { params, body: { timeout: 3600 } },
    { params, body: { timeout: null } },
  ]) {
    const { response } = await client.POST("/sandboxes/{sandboxId}/resume", options);
    assert.equal(response.status, 202);
  }

  assert.equal(requests.length, 4);
  assert.deepEqual(requests.map(({ body }) => body), ["", "{}", '{"timeout":3600}', '{"timeout":null}']);
  for (const { method, url } of requests) {
    assert.equal(method, "POST");
    assert.equal(url, `${baseUrl}/sandboxes/sandbox-1/resume`);
  }
});

test("Resume adapter keeps the lifetime separate from the abort signal", async () => {
  const requests = [];
  const adapter = new SandboxesAdapter(createLifecycleClient({
    baseUrl: "http://sandbox.test/v1",
    fetch: async (request) => {
      requests.push(await request.text());
      return new Response(null, { status: 202, headers: { "Content-Length": "0" } });
    },
  }));
  await adapter.resumeSandbox("sandbox-1");
  await adapter.resumeSandbox("sandbox-1", new AbortController().signal, 3600);
  for (const invalid of [0, -1, 1.5, Infinity]) {
    await assert.rejects(adapter.resumeSandbox("sandbox-1", undefined, invalid), RangeError);
  }
  assert.deepEqual(requests, ["", '{"timeout":3600}']);
});

function createAdapter() {
  const requests = [];
  const rawRequests = [];
  const client = {
    async POST(path, options) {
      assert.equal(path, "/sandboxes");
      rawRequests.push(options.body);
      requests.push(JSON.parse(JSON.stringify(options.body)));
      return {
        data: {
          id: "sandbox-1",
          status: { state: "Running" },
          entrypoint: ["sleep", "infinity"],
          createdAt: "2026-08-20T00:00:00Z",
          expiresAt: null,
        },
        response: new Response(null, { status: 202 }),
      };
    },
  };
  return { adapter: new SandboxesAdapter(client), rawRequests, requests };
}

test("createSandbox forwards lifecycle hooks in the standard request body", async () => {
  const { adapter, requests } = createAdapter();
  const lifecycle = {
    preStart: { command: ["/opt/hooks/restore.sh"], timeoutSeconds: 60 },
    periodic: [
      {
        name: "checkpoint",
        schedule: "*/5 * * * *",
        command: ["/opt/hooks/checkpoint.sh"],
        timeoutSeconds: 30,
      },
    ],
  };
  const expectedLifecycle = structuredClone(lifecycle);

  await adapter.createSandbox({ lifecycle });

  assert.deepEqual(requests[0].lifecycle, expectedLifecycle);
  assert.deepEqual(lifecycle, expectedLifecycle);
});

test("createSandbox omits lifecycle when it is not configured", async () => {
  const { adapter, rawRequests, requests } = createAdapter();

  await adapter.createSandbox({ lifecycle: undefined });

  assert.equal(Object.hasOwn(requests[0], "lifecycle"), false);
  assert.equal(Object.hasOwn(rawRequests[0], "lifecycle"), false);
});

test("createSandbox normalizes an empty lifecycle to absent", async () => {
  for (const lifecycle of [
    {},
    { periodic: [] },
    { preStart: undefined, periodic: [] },
    { preStart: null, periodic: null },
  ]) {
    const { adapter, rawRequests, requests } = createAdapter();
    const request = { lifecycle };
    const lifecycleSnapshot = structuredClone(lifecycle);

    await adapter.createSandbox(request);

    assert.equal(Object.hasOwn(requests[0], "lifecycle"), false);
    assert.equal(Object.hasOwn(rawRequests[0], "lifecycle"), false);
    assert.equal(Object.hasOwn(request, "lifecycle"), true);
    assert.deepEqual(request.lifecycle, lifecycleSnapshot);
  }
});

test("createSandbox omits empty periodic when preStart is configured", async () => {
  const { adapter, rawRequests, requests } = createAdapter();
  const lifecycle = { preStart: { command: ["true"] }, periodic: [] };
  const request = { lifecycle };
  const lifecycleSnapshot = structuredClone(lifecycle);

  await adapter.createSandbox(request);

  assert.deepEqual(requests[0].lifecycle, { preStart: { command: ["true"] } });
  assert.equal(Object.hasOwn(rawRequests[0].lifecycle, "periodic"), false);
  assert.equal(Object.hasOwn(request, "lifecycle"), true);
  assert.deepEqual(lifecycle, lifecycleSnapshot);
});

test("createSandbox preserves invalid periodic values for server validation", async () => {
  const { adapter, requests } = createAdapter();

  await adapter.createSandbox({ lifecycle: { periodic: { schedule: "@hourly" } } });

  assert.deepEqual(requests[0].lifecycle, { periodic: { schedule: "@hourly" } });
});

test("createSandbox preserves future lifecycle hooks", async () => {
  const { adapter, requests } = createAdapter();
  const lifecycle = { preTerminate: { command: ["/opt/hooks/flush.sh"] } };
  const expectedLifecycle = structuredClone(lifecycle);

  await adapter.createSandbox({ lifecycle });

  assert.deepEqual(requests[0].lifecycle, expectedLifecycle);
  assert.deepEqual(lifecycle, expectedLifecycle);
});

test("createSandbox forwards lifecycle.idlePolicy (OSEP-0024)", async () => {
  const { adapter, requests } = createAdapter();
  const lifecycle = {
    idlePolicy: {
      idleTimeoutSeconds: 300,
      onIdle: "pause",
      wakeOnAccess: true,
      activeProbe: { port: 8080, path: "/active", timeoutSeconds: 2 },
    },
  };
  const expectedLifecycle = structuredClone(lifecycle);

  await adapter.createSandbox({ lifecycle });

  assert.deepEqual(requests[0].lifecycle, expectedLifecycle);
});

test("createSandboxFromTemplate forwards the idle policy as lifecycle.idlePolicy", async () => {
  const { adapter, requests } = createAdapter();

  await adapter.createSandboxFromTemplate({
    templateId: "tpl_1",
    timeout: 3600,
    idlePolicy: { idleTimeoutSeconds: 300, onIdle: "pause", wakeOnAccess: true },
  });

  assert.deepEqual(requests[0].lifecycle, {
    idlePolicy: { idleTimeoutSeconds: 300, onIdle: "pause", wakeOnAccess: true },
  });
});

test("createSandboxFromTemplate omits lifecycle when no idle policy is set", async () => {
  const { adapter, requests } = createAdapter();

  await adapter.createSandboxFromTemplate({ templateId: "tpl_1", timeout: 3600 });

  assert.equal(Object.hasOwn(requests[0], "lifecycle"), false);
});

test("deleteSandbox forwards AbortSignal to the transport", async () => {
  const controller = new AbortController();
  let deleteOptions;
  const adapter = new SandboxesAdapter({
    async DELETE(path, options) {
      assert.equal(path, "/sandboxes/{sandboxId}");
      deleteOptions = options;
      return { response: new Response(null, { status: 204 }) };
    },
  });

  await adapter.deleteSandbox("sandbox-1", controller.signal);

  assert.equal(deleteOptions.params.path.sandboxId, "sandbox-1");
  assert.equal(deleteOptions.signal, controller.signal);
});

for (const [name, makeResponse] of [
  ["Content-Length: 0", () => new Response(null, { status: 502, headers: { "Content-Length": "0" } })],
  ["an empty chunked body", () => new Response("", { status: 502 })],
]) {
  test(`deleteSandbox rejects a non-2xx response with ${name}`, async () => {
    // A real openapi-fetch client: for an empty error body it returns no
    // `error`, so the status code is the only signal that the call failed.
    const client = createClient({ baseUrl: "http://lifecycle.test", fetch: async () => makeResponse() });
    const adapter = new SandboxesAdapter(client);

    await assert.rejects(adapter.deleteSandbox("sandbox-1"), (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 502);
      return true;
    });
  });
}

test("pause accepts an empty 202 without Content-Length", async () => {
  const requests = [];
  const adapter = new SandboxesAdapter(createLifecycleClient({
    baseUrl: "http://sandbox.test/v1",
    fetch: async (request) => {
      requests.push([request.method, request.url, await request.text()]);
      return new Response("", { status: 202 });
    },
  }));

  await adapter.pauseSandbox("fsb-test");
  assert.deepEqual(requests, [["POST", "http://sandbox.test/v1/sandboxes/fsb-test/pause", ""]]);
});

for (const timeout of [undefined, 60]) {
  test(`resume accepts an empty 202 without Content-Length (timeout=${timeout})`, async () => {
    const requests = [];
    const adapter = new SandboxesAdapter(createLifecycleClient({
      baseUrl: "http://sandbox.test/v1",
      fetch: async (request) => {
        requests.push(await request.text());
        return new Response("", { status: 202 });
      },
    }));

    await adapter.resumeSandbox("fsb-test", undefined, timeout);
    assert.deepEqual(requests, [timeout === undefined ? "" : '{"timeout":60}']);
  });
}

test("resume preserves a structured rejection without Content-Length", async () => {
  const error = { code: "INVALID_PARAMETER", message: "Resume timeout is too large." };
  const adapter = new SandboxesAdapter(createLifecycleClient({
    baseUrl: "http://sandbox.test/v1",
    fetch: async () => new Response(JSON.stringify(error), {
      status: 400,
      headers: { "Content-Type": "application/json", "X-Request-ID": "resume-1" },
    }),
  }));

  await assert.rejects(adapter.resumeSandbox("fsb-test", undefined, 60), (err) => {
    assert.ok(err instanceof SandboxApiException);
    assert.equal(err.statusCode, 400);
    assert.equal(err.error.code, error.code);
    assert.equal(err.requestId, "resume-1");
    return true;
  });
});
