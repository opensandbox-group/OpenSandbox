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

import { ConnectionConfig, InvalidArgumentException, Sandbox } from "../dist/index.js";

function createRecordingFetch() {
  const calls = [];
  const fetch = async (input, init) => {
    const request = new Request(input, init);
    const { pathname } = new URL(request.url);
    calls.push(`${request.method} ${pathname}`);
    if (request.method === "DELETE") return new Response(null, { status: 204 });
    if (request.method === "GET") {
      return Response.json({ endpoint: "sandbox.test:44772", headers: {} });
    }
    return Response.json(
      {
        id: "sbx-1",
        status: { state: "Running" },
        createdAt: "2026-01-02T03:04:05Z",
        entrypoint: ["sleep", "600"],
      },
      { status: 202 },
    );
  };
  return { fetch, calls };
}

const operations = {
  create: (options) => Sandbox.create({ image: "python:3.12", ...options }),
  createFromTemplate: (options) =>
    Sandbox.createFromTemplate({ templateId: "tpl-1", timeoutSeconds: 600, ...options }),
};

function createOptions(fetch, readyTimeoutSeconds, skipHealthCheck) {
  const connectionConfig = new ConnectionConfig({ domain: "sandbox.test", disableMetrics: true });
  connectionConfig.withTransportIfMissing = () => connectionConfig;
  Object.defineProperty(connectionConfig, "fetch", { value: fetch });
  return { connectionConfig, readyTimeoutSeconds, skipHealthCheck };
}

for (const [name, run] of Object.entries(operations)) {
  for (const readyTimeoutSeconds of [0, -1, NaN, Infinity]) {
    for (const skipHealthCheck of [false, true]) {
      test(`Sandbox.${name} rejects readyTimeoutSeconds ${readyTimeoutSeconds} before any request (skipHealthCheck=${skipHealthCheck})`, async () => {
        const { fetch, calls } = createRecordingFetch();

        await assert.rejects(
          run(createOptions(fetch, readyTimeoutSeconds, skipHealthCheck)),
          InvalidArgumentException,
        );
        assert.deepEqual(calls, []);
      });
    }
  }

  test(`Sandbox.${name} sends the create request with a positive readyTimeoutSeconds`, async () => {
    const { fetch, calls } = createRecordingFetch();

    const sandbox = await run(createOptions(fetch, 5, true));
    assert.equal(sandbox.id, "sbx-1");
    assert.equal(calls[0], "POST /v1/sandboxes");
  });
}
