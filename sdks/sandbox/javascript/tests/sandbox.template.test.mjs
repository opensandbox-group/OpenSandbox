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
import { once } from "node:events";
import { createServer } from "node:http";
import test from "node:test";

import {
  ConnectionConfig,
  DEFAULT_EXECD_PORT,
  EgressRouting,
  Sandbox,
  SandboxOrigin,
} from "../dist/index.js";

function createTemplateFactory({
  includeNetworkPolicyStack = true,
  execdOrigin,
  execdEgressRouting,
} = {}) {
  const calls = [];
  const createdRequests = [];
  const policyOps = [];
  const networkPolicyEgress = {
    async getPolicy() {
      policyOps.push("getPolicy");
      return {
        defaultAction: "deny",
        egress: [{ action: "allow", target: "pypi.org" }],
      };
    },
    async patchRules(rules) {
      policyOps.push(["patchRules", rules]);
    },
    async deleteRules(targets) {
      policyOps.push(["deleteRules", targets]);
    },
  };
  const sandboxes = {
    async createSandbox(req) {
      createdRequests.push(req);
      return {
        id: "sbx-created",
        status: { state: "Running" },
        entrypoint: [],
        createdAt: "2026-09-01T00:00:00Z",
        expiresAt: null,
      };
    },
    async createSandboxFromTemplate(req) {
      createdRequests.push(req);
      return {
        id: "sbx-tpl",
        status: { state: "Running" },
        entrypoint: [],
        createdAt: "2026-09-01T00:00:00Z",
        expiresAt: null,
      };
    },
    async getSandbox() {
      throw new Error("not implemented");
    },
    async listSandboxes() {
      throw new Error("not implemented");
    },
    async deleteSandbox() {},
    async pauseSandbox() {},
    async resumeSandbox() {},
    async getSandboxEndpoint(_sandboxId, port) {
      calls.push(["getSandboxEndpoint", port]);
      const endpoint = { endpoint: `127.0.0.1:${port}`, headers: {} };
      if (execdOrigin != null && port === DEFAULT_EXECD_PORT) {
        endpoint.origin = execdOrigin;
      }
      if (execdEgressRouting != null && port === DEFAULT_EXECD_PORT) {
        endpoint.egressRouting = execdEgressRouting;
      }
      return endpoint;
    },
  };
  const adapterFactory = {
    createLifecycleStack() {
      return { sandboxes };
    },
    createExecdStack() {
      calls.push(["createExecdStack"]);
      return { commands: {}, files: {}, health: {}, metrics: {} };
    },
    createEgressStack() {
      calls.push(["createEgressStack"]);
      return {
        egress: {
          async getPolicy() {
            return { defaultAction: "deny", egress: [] };
          },
          async patchRules() {},
          async deleteRules() {},
        },
      };
    },
  };
  if (includeNetworkPolicyStack) {
    adapterFactory.createNetworkPolicyStack = (opts) => {
      calls.push(["createNetworkPolicyStack", opts.sandboxId]);
      return { egress: networkPolicyEgress };
    };
  }
  return { adapterFactory, calls, createdRequests, policyOps };
}

test("Sandbox.createFromTemplate creates via the template request and routes egress through the control plane", async () => {
  const { adapterFactory, calls, createdRequests, policyOps } = createTemplateFactory();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  const sandbox = await Sandbox.createFromTemplate({
    adapterFactory,
    connectionConfig,
    templateId: "tpl_123",
    timeoutSeconds: 300,
    metadata: { team: "apollo" },
    networkPolicy: { egress: [{ action: "allow", target: "pypi.org" }] },
    extensions: { "storage.id": "ext-1" },
    skipHealthCheck: true,
  });

  assert.equal(sandbox.id, "sbx-tpl");
  assert.equal(sandbox.origin, SandboxOrigin.TEMPLATE);
  assert.deepEqual(createdRequests, [
    {
      templateId: "tpl_123",
      timeout: 300,
      metadata: { team: "apollo" },
      networkPolicy: {
        defaultAction: "deny",
        egress: [{ action: "allow", target: "pypi.org" }],
      },
      extensions: { "storage.id": "ext-1" },
    },
  ]);
  // Template-backed sandboxes have no egress sidecar endpoint.
  assert.deepEqual(
    calls.filter(([method]) => method === "getSandboxEndpoint").map(([, port]) => port),
    [DEFAULT_EXECD_PORT],
  );
  assert.equal(calls.filter(([method]) => method === "createEgressStack").length, 0);
  assert.deepEqual(
    calls.find(([method]) => method === "createNetworkPolicyStack"),
    ["createNetworkPolicyStack", "sbx-tpl"],
  );

  await sandbox.patchEgressRules([{ action: "allow", target: "www.github.com" }]);
  assert.deepEqual(await sandbox.getEgressPolicy(), {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "pypi.org" }],
  });
  assert.deepEqual(policyOps, [
    ["patchRules", [{ action: "allow", target: "www.github.com" }]],
    "getPolicy",
  ]);
});

for (const [name, envOptions] of [
  ["non-empty env", { env: { APP_MODE: "test", EMPTY: "", UNICODE: "中文=value\nnext" } }],
  ["omitted env", {}],
  ["empty env", { env: {} }],
]) {
  test(`Sandbox.createFromTemplate sends ${name} through the default HTTP stack`, async (t) => {
    const requests = [];
    const server = createServer(async (request, response) => {
      requests.push([request.method, request.url]);
      if (request.method === "POST" && request.url === "/v1/sandboxes") {
        const chunks = [];
        for await (const chunk of request) chunks.push(chunk);
        requests[requests.length - 1].push(JSON.parse(Buffer.concat(chunks).toString()));
        response.writeHead(202, { "Content-Type": "application/json" }).end(JSON.stringify({
          id: "sbx-tpl",
          status: { state: "Running" },
          entrypoint: ["sleep", "infinity"],
          createdAt: "2026-09-01T00:00:00Z",
          expiresAt: null,
        }));
      } else if (request.method === "GET" && request.url === `/v1/sandboxes/sbx-tpl/endpoints/${DEFAULT_EXECD_PORT}?use_server_proxy=false`) {
        response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({
          endpoint: `127.0.0.1:${server.address().port}`,
          headers: {},
        }));
      } else {
        response.writeHead(404).end();
      }
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    t.after(() => new Promise((resolve, reject) => server.close((err) => err ? reject(err) : resolve())));

    const originalOptions = structuredClone(envOptions);
    const sandbox = await Sandbox.createFromTemplate({
      connectionConfig: {
        domain: `http://127.0.0.1:${server.address().port}`,
        disableMetrics: true,
      },
      templateId: "tpl_123",
      timeoutSeconds: 300,
      ...envOptions,
      skipHealthCheck: true,
    });
    try {
      assert.equal(sandbox.origin, SandboxOrigin.TEMPLATE);
      assert.deepEqual(requests, [
        ["POST", "/v1/sandboxes", {
          templateId: "tpl_123",
          timeout: 300,
          metadata: {},
          extensions: {},
          ...originalOptions,
        }],
        ["GET", `/v1/sandboxes/sbx-tpl/endpoints/${DEFAULT_EXECD_PORT}?use_server_proxy=false`],
      ]);
      assert.deepEqual(envOptions, originalOptions);
    } finally {
      await sandbox.close();
    }
  });
}

test("Sandbox.createFromTemplate forwards secureAccess through the default HTTP stack", async (t) => {
  const requests = [];
  const server = createServer(async (request, response) => {
    requests.push([request.method, request.url]);
    if (request.method === "POST" && request.url === "/v1/sandboxes") {
      const chunks = [];
      for await (const chunk of request) chunks.push(chunk);
      requests[requests.length - 1].push(JSON.parse(Buffer.concat(chunks).toString()));
      response.writeHead(202, { "Content-Type": "application/json" }).end(JSON.stringify({
        id: "sbx-tpl",
        status: { state: "Running" },
        entrypoint: ["sleep", "infinity"],
        createdAt: "2026-09-01T00:00:00Z",
        expiresAt: null,
      }));
    } else if (request.method === "GET" && request.url === `/v1/sandboxes/sbx-tpl/endpoints/${DEFAULT_EXECD_PORT}?use_server_proxy=false`) {
      response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({
        endpoint: `127.0.0.1:${server.address().port}`,
        headers: {},
      }));
    } else {
      response.writeHead(404).end();
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => new Promise((resolve, reject) => server.close((err) => err ? reject(err) : resolve())));

  const sandbox = await Sandbox.createFromTemplate({
    connectionConfig: {
      domain: `http://127.0.0.1:${server.address().port}`,
      disableMetrics: true,
    },
    templateId: "tpl_123",
    timeoutSeconds: 300,
    secureAccess: true,
    skipHealthCheck: true,
  });
  try {
    assert.deepEqual(requests, [
      ["POST", "/v1/sandboxes", {
        templateId: "tpl_123",
        timeout: 300,
        metadata: {},
        extensions: {},
        secureAccess: true,
      }],
      ["GET", `/v1/sandboxes/sbx-tpl/endpoints/${DEFAULT_EXECD_PORT}?use_server_proxy=false`],
    ]);
  } finally {
    await sandbox.close();
  }
});

test("Sandbox.createFromTemplate falls back to an unavailable Credential Vault when the factory omits it", async () => {
  const { adapterFactory } = createTemplateFactory();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  const sandbox = await Sandbox.createFromTemplate({
    adapterFactory,
    connectionConfig,
    templateId: "tpl_123",
    timeoutSeconds: 300,
    skipHealthCheck: true,
  });

  await assert.rejects(
    () => sandbox.credentialVault.get(),
    /does not provide credentialVault/,
  );
});

test("Sandbox.createFromTemplate routes Credential Vault through the factory's network policy stack", async () => {
  const vaultOps = [];
  const credentialVault = {
    async create(request) {
      vaultOps.push(["create", request]);
      return { revision: 1, credentials: [], bindings: [] };
    },
    async get() {
      vaultOps.push("get");
      return { revision: 2, credentials: [], bindings: [] };
    },
    async patch(request) {
      vaultOps.push(["patch", request]);
      return { revision: 3, credentials: [], bindings: [] };
    },
    async delete() {
      vaultOps.push("delete");
    },
    async listCredentials() {
      return [];
    },
    async getCredential() {
      throw new Error("not implemented");
    },
    async listBindings() {
      return [];
    },
    async getBinding() {
      throw new Error("not implemented");
    },
  };
  const { adapterFactory } = createTemplateFactory();
  adapterFactory.createNetworkPolicyStack = () => ({ egress: {}, credentialVault });

  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  const sandbox = await Sandbox.createFromTemplate({
    adapterFactory,
    connectionConfig,
    templateId: "tpl_123",
    timeoutSeconds: 300,
    skipHealthCheck: true,
  });

  const state = await sandbox.credentialVault.get();
  assert.equal(state.revision, 2);
  await sandbox.credentialVault.create({ credentials: [], bindings: [] });
  await sandbox.credentialVault.patch({ expectedRevision: 2 });
  await sandbox.credentialVault.delete();
  assert.deepEqual(vaultOps, [
    "get",
    ["create", { credentials: [], bindings: [] }],
    ["patch", { expectedRevision: 2 }],
    "delete",
  ]);
});

test("Sandbox.createFromTemplate requires a template id", async () => {
  const { adapterFactory } = createTemplateFactory();
  for (const templateId of ["", "   "]) {
    await assert.rejects(
      Sandbox.createFromTemplate({
        adapterFactory,
        connectionConfig: { domain: "http://127.0.0.1:8080" },
        templateId,
        timeoutSeconds: 300,
        skipHealthCheck: true,
      }),
      /Template ID must be specified/,
    );
  }
});

test("Sandbox.createFromTemplate requires a finite timeoutSeconds", async () => {
  const { adapterFactory } = createTemplateFactory();
  for (const timeoutSeconds of [undefined, Number.NaN, Number.POSITIVE_INFINITY]) {
    await assert.rejects(
      Sandbox.createFromTemplate({
        adapterFactory,
        connectionConfig: { domain: "http://127.0.0.1:8080" },
        templateId: "tpl_123",
        timeoutSeconds,
        skipHealthCheck: true,
      }),
      /timeoutSeconds must be a finite number/,
    );
  }
});

test("Sandbox.createFromTemplate requires a template-aware adapter factory", async () => {
  const { adapterFactory } = createTemplateFactory({ includeNetworkPolicyStack: false });

  await assert.rejects(
    Sandbox.createFromTemplate({
      adapterFactory,
      connectionConfig: { domain: "http://127.0.0.1:8080" },
      templateId: "tpl_123",
      timeoutSeconds: 300,
      skipHealthCheck: true,
    }),
    /does not provide createNetworkPolicyStack/,
  );
});

test("Sandbox.create detects template-backed sandboxes from the endpoint origin header", async () => {
  const { adapterFactory, calls } = createTemplateFactory({ execdOrigin: "template" });
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  const sandbox = await Sandbox.create({
    adapterFactory,
    connectionConfig,
    image: "python:3.12",
    timeoutSeconds: null,
    skipHealthCheck: true,
  });

  assert.equal(sandbox.id, "sbx-created");
  assert.equal(sandbox.origin, SandboxOrigin.TEMPLATE);
  assert.deepEqual(
    calls.filter(([method]) => method === "getSandboxEndpoint").map(([, port]) => port),
    [DEFAULT_EXECD_PORT],
  );
  assert.equal(calls.filter(([method]) => method === "createEgressStack").length, 0);
  await assert.rejects(() => sandbox.credentialVault.get(), /does not provide credentialVault/);
});

test("Sandbox.connect detects template-backed sandboxes from the endpoint origin header", async () => {
  const { adapterFactory, calls } = createTemplateFactory({ execdOrigin: "template" });
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  const sandbox = await Sandbox.connect({
    adapterFactory,
    connectionConfig,
    sandboxId: "sbx-tpl",
    skipHealthCheck: true,
  });

  assert.equal(sandbox.origin, SandboxOrigin.TEMPLATE);
  assert.deepEqual(
    calls.filter(([method]) => method === "getSandboxEndpoint").map(([, port]) => port),
    [DEFAULT_EXECD_PORT],
  );
  assert.equal(calls.filter(([method]) => method === "createEgressStack").length, 0);
  assert.deepEqual(await sandbox.getEgressPolicy(), {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "pypi.org" }],
  });
});

test("Sandbox.connect keeps the sidecar egress for non-template sandboxes", async () => {
  const { adapterFactory, calls } = createTemplateFactory();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  const sandbox = await Sandbox.connect({
    adapterFactory,
    connectionConfig,
    sandboxId: "sbx-1",
    skipHealthCheck: true,
  });

  assert.equal(sandbox.origin, SandboxOrigin.UNKNOWN);
  assert.ok(
    calls.some(([method]) => method === "createEgressStack"),
    "expected the sidecar egress stack to be created",
  );
});

test("Sandbox.createFromTemplate forwards the idle policy as lifecycle.idlePolicy", async () => {
  const { adapterFactory, createdRequests } = createTemplateFactory();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => connectionConfig;

  await Sandbox.createFromTemplate({
    adapterFactory,
    connectionConfig,
    templateId: "tpl_123",
    timeoutSeconds: 300,
    idlePolicy: {
      idleTimeoutSeconds: 300,
      onIdle: "pause",
      wakeOnAccess: true,
      activeProbe: { port: 8080, path: "/active" },
    },
    skipHealthCheck: true,
  });

  assert.equal(createdRequests.length, 1);
  // Service-level request carries the idle policy at the top level; the
  // adapter maps it to `lifecycle.idlePolicy` on the wire (covered in
  // sandboxes.lifecycle.test.mjs).
  assert.deepEqual(createdRequests[0].idlePolicy, {
    idleTimeoutSeconds: 300,
    onIdle: "pause",
    wakeOnAccess: true,
    activeProbe: { port: 8080, path: "/active" },
  });
});

test("Sandbox.createFromTemplate rejects an invalid idle policy before allocating transport resources", async () => {
  const { adapterFactory } = createTemplateFactory();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  connectionConfig.withTransportIfMissing = () => {
    throw new Error("transport must not be allocated for an invalid idle policy");
  };

  await assert.rejects(
    Sandbox.createFromTemplate({
      adapterFactory,
      connectionConfig,
      templateId: "tpl_123",
      timeoutSeconds: 300,
      idlePolicy: { idleTimeoutSeconds: 10, onIdle: "pause" },
      skipHealthCheck: true,
    }),
    /idleTimeoutSeconds must be an integer between 30 and 86400/
  );
});

test("Sandbox.create, connect, and resume route egress via control plane on OPEN-SANDBOX-EGRESS-ROUTING without forging template origin", async () => {
  for (const mode of ["create", "connect", "resume"]) {
    const { adapterFactory, calls, policyOps } = createTemplateFactory({
      execdEgressRouting: EgressRouting.CONTROL_PLANE,
    });
    const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
    connectionConfig.withTransportIfMissing = () => connectionConfig;
    connectionConfig.withFreshTransport = () => connectionConfig;

    let sandbox;
    if (mode === "create") {
      sandbox = await Sandbox.create({
        adapterFactory,
        connectionConfig,
        image: "python:3.12",
        timeoutSeconds: null,
        skipHealthCheck: true,
      });
    } else if (mode === "connect") {
      sandbox = await Sandbox.connect({
        adapterFactory,
        connectionConfig,
        sandboxId: "sbx-cp",
        skipHealthCheck: true,
      });
    } else {
      sandbox = await Sandbox.resume({
        adapterFactory,
        connectionConfig,
        sandboxId: "sbx-cp",
        skipHealthCheck: true,
      });
    }

    assert.equal(sandbox.origin, SandboxOrigin.UNKNOWN);
    assert.deepEqual(
      calls.filter(([method]) => method === "getSandboxEndpoint").map(([, port]) => port),
      [DEFAULT_EXECD_PORT],
    );
    assert.equal(calls.filter(([method]) => method === "createEgressStack").length, 0);
    assert.deepEqual(await sandbox.getEgressPolicy(), {
      defaultAction: "deny",
      egress: [{ action: "allow", target: "pypi.org" }],
    });
    assert.deepEqual(policyOps, ["getPolicy"]);
  }
});
