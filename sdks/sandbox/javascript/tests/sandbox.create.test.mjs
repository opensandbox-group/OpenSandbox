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

import {
  ConnectionConfig,
  DEFAULT_EGRESS_PORT,
  DEFAULT_EXECD_PORT,
  DEFAULT_TIMEOUT_SECONDS,
  Sandbox,
} from "../dist/index.js";

function createAdapterFactory({ includeCredentialVault = true } = {}) {
  const recordedRequests = [];
  const endpointCalls = [];
  const egressStackCalls = [];
  const policyOnlyEgressService = {
    async getPolicy() {
      return {
        defaultAction: "deny",
        egress: [{ action: "allow", target: "pypi.org" }],
      };
    },
    async patchRules() {},
    async deleteRules() {},
  };
  const credentialVaultService = {
    async create() {
      return { revision: 1, credentials: [], bindings: [] };
    },
    async get() {
      return { revision: 1, credentials: [], bindings: [] };
    },
    async patch() {
      return { revision: 2, credentials: [], bindings: [] };
    },
    async delete() {},
    async listCredentials() {
      return [];
    },
    async getCredential(name) {
      return { name, sourceType: "inline", revision: 1 };
    },
    async listBindings() {
      return [];
    },
    async getBinding(name) {
      return { name, revision: 1 };
    },
  };
  const egressService = includeCredentialVault
    ? { ...policyOnlyEgressService, ...credentialVaultService }
    : policyOnlyEgressService;
  const sandboxes = {
    async createSandbox(req) {
      recordedRequests.push(req);
      return { id: "sandbox-test-id", expiresAt: null };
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
    async renewSandboxExpiration() {
      throw new Error("not implemented");
    },
    async getSandboxEndpoint(_sandboxId, port) {
      endpointCalls.push(port);
      return { endpoint: `127.0.0.1:${port}`, headers: { "x-port": String(port) } };
    },
  };

  const adapterFactory = {
    createLifecycleStack() {
      return { sandboxes };
    },
    createExecdStack() {
      return {
        commands: {},
        files: {},
        health: {},
        metrics: {},
      };
    },
    createEgressStack(opts) {
      egressStackCalls.push(opts);
      return { egress: egressService };
    },
  };

  return { adapterFactory, recordedRequests, endpointCalls, egressStackCalls };
}

test("Sandbox.create omits timeout when timeoutSeconds is null", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    timeoutSeconds: null,
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.ok(!Object.hasOwn(recordedRequests[0], "timeout"));
});

test("Sandbox.create forwards secureAccess", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    secureAccess: true,
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.equal(recordedRequests[0].secureAccess, true);
});

test("Sandbox.create forwards credentialProxy", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    credentialProxy: { enabled: true },
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.deepEqual(recordedRequests[0].credentialProxy, { enabled: true });
});

test("Sandbox.create forwards lifecycle hooks", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();
  const lifecycle = {
    preStart: { command: ["/opt/hooks/restore.sh"], timeoutSeconds: 120 },
    periodic: [
      {
        name: "backup-home",
        schedule: "@every 5m",
        command: ["/opt/hooks/backup.sh"],
      },
    ],
  };
  const expectedLifecycle = structuredClone(lifecycle);

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    lifecycle,
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.deepEqual(recordedRequests[0].lifecycle, expectedLifecycle);
});

test("Sandbox.create forwards windows platform values", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    platform: { os: "windows", arch: "amd64" },
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.deepEqual(recordedRequests[0].platform, { os: "windows", arch: "amd64" });
});

test("Sandbox.create floors finite timeoutSeconds", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    timeoutSeconds: 61.9,
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.equal(recordedRequests[0].timeout, 61);
});

test("Sandbox.create uses the default timeout when timeoutSeconds is undefined", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.equal(recordedRequests[0].timeout, DEFAULT_TIMEOUT_SECONDS);
  assert.deepEqual(recordedRequests[0].entrypoint, ["tail", "-f", "/dev/null"]);
});

test("Sandbox.create rejects non-finite timeoutSeconds", async () => {
  for (const timeoutSeconds of [Number.NaN, Number.POSITIVE_INFINITY, Number.NEGATIVE_INFINITY]) {
    const { adapterFactory } = createAdapterFactory();
    await assert.rejects(
      Sandbox.create({
        adapterFactory,
        connectionConfig: { domain: "http://127.0.0.1:8080" },
        image: "python:3.12",
        timeoutSeconds,
        skipHealthCheck: true,
      }),
      /timeoutSeconds must be a finite number/
    );
  }
});

for (const [name, options] of [
  ["omitted", {}],
  ["empty", { entrypoint: [] }],
  ["custom", { entrypoint: ["python", "app.py"] }],
]) {
  test(`Sandbox.create sends snapshot restore with ${name} entrypoint`, async (t) => {
    const config = new ConnectionConfig({
      domain: "http://127.0.0.1:8080",
      disableMetrics: true,
    }).withTransportIfMissing();
    t.after(() => config.closeTransport());
    let body;
    Object.defineProperty(config, "fetch", {
      value: async (input, init) => {
        const request = new Request(input, init);
        const path = new URL(request.url).pathname;
        if (request.method === "POST" && path === "/v1/sandboxes") {
          body = await request.json();
          return Response.json({ id: "sbx", status: { state: "Running" },
            createdAt: "2026-01-01T00:00:00Z", entrypoint: [] }, { status: 201 });
        }
        assert.match(path, /^\/v1\/sandboxes\/sbx\/endpoints\/\d+$/);
        return Response.json({ endpoint: "127.0.0.1:44772" }, {
          headers: { "OPEN-SANDBOX-ORIGIN": "template" },
        });
      },
    });
    const sandbox = await Sandbox.create({
      ...options,
      snapshotId: "snap-123",
      connectionConfig: config,
      skipHealthCheck: true,
    });
    t.after(() => sandbox.close());
    assert.equal(body.snapshotId, "snap-123");
    assert.equal(Object.hasOwn(body, "image"), false);
    assert.equal(Object.hasOwn(body, "entrypoint"), Object.hasOwn(options, "entrypoint"));
    assert.deepEqual(body.entrypoint, options.entrypoint);
  });
}

for (const [name, options, expectedLimits] of [
  ["default-resources", {}, { cpu: "1", memory: "2Gi" }],
  ["inherit-resources", { inheritSnapshotResources: true }, undefined],
  [
    "partial-override",
    { inheritSnapshotResources: true, resource: { memory: "4Gi" } },
    { memory: "4Gi" },
  ],
]) {
  test(`Sandbox.create serializes snapshot resourceLimits (${name})`, async (t) => {
    const config = new ConnectionConfig({
      domain: "http://127.0.0.1:8080",
      disableMetrics: true,
    }).withTransportIfMissing();
    t.after(() => config.closeTransport());
    let body;
    Object.defineProperty(config, "fetch", {
      value: async (input, init) => {
        const request = new Request(input, init);
        const path = new URL(request.url).pathname;
        if (request.method === "POST" && path === "/v1/sandboxes") {
          body = await request.json();
          return Response.json(
            {
              id: "sbx",
              status: { state: "Running" },
              createdAt: "2026-01-01T00:00:00Z",
              entrypoint: [],
            },
            { status: 201 }
          );
        }
        assert.match(path, /^\/v1\/sandboxes\/sbx\/endpoints\/\d+$/);
        return Response.json({ endpoint: "127.0.0.1:44772" });
      },
    });
    const sandbox = await Sandbox.create({
      ...options,
      snapshotId: "snap-123",
      connectionConfig: config,
      skipHealthCheck: true,
    });
    t.after(() => sandbox.close());
    assert.equal(body.snapshotId, "snap-123");
    if (expectedLimits === undefined) {
      assert.equal(Object.hasOwn(body, "resourceLimits"), false);
    } else {
      assert.deepEqual(body.resourceLimits, expectedLimits);
    }
  });
}

test("Sandbox.create requires exactly one startup source", async () => {
  const { adapterFactory } = createAdapterFactory();

  for (const invalidOpts of [
    {},
    { extensions: { poolRef: " " } },
    { snapshotId: "snap-123", extensions: { poolRef: "python-pool" } },
    { image: "python:3.12", snapshotId: "snap-123" },
    { inheritSnapshotResources: true, extensions: { poolRef: "python-pool" } },
  ]) {
    await assert.rejects(
      Sandbox.create({
        adapterFactory,
        connectionConfig: { domain: "http://127.0.0.1:8080" },
        skipHealthCheck: true,
        ...invalidOpts,
      }),
      /Specify exactly one of image or snapshotId|snapshotId cannot be used together with extensions\.poolRef|inheritSnapshotResources requires a snapshot ID/
    );
  }
});

for (const [name, poolRef, extraOptions, expectedFields] of [
  ["pool-only", "python-pool", {}, {}],
  ["blank-snapshot", "python-pool", { snapshotId: " " }, {}],
  [
    "explicit-fields",
    "*",
    { entrypoint: ["sleep", "30"], resource: { cpu: "2" } },
    { entrypoint: ["sleep", "30"], resourceLimits: { cpu: "2" } },
  ],
  [
    "image-with-pool",
    "python-pool",
    { image: "python:3.11" },
    {
      image: { uri: "python:3.11" },
      entrypoint: ["tail", "-f", "/dev/null"],
      resourceLimits: { cpu: "1", memory: "2Gi" },
    },
  ],
]) {
  test(`Sandbox.create supports poolRef (${name}) and kill`, async (t) => {
    const config = new ConnectionConfig({
      domain: "http://127.0.0.1:8080",
      disableMetrics: true,
    }).withTransportIfMissing();
    t.after(() => config.closeTransport());
    const requests = [];
    Object.defineProperty(config, "fetch", {
      value: async (input, init) => {
        const request = new Request(input, init);
        const path = new URL(request.url).pathname;
        if (request.method === "POST" && path === "/v1/sandboxes") {
          const body = await request.json();
          requests.push({ method: request.method, path, body });
          const responsePayload = {
            id: "allocated-id",
            status: { state: "Running" },
            createdAt: "2026-01-01T00:00:00Z",
            ...(Object.hasOwn(expectedFields, "entrypoint")
              ? { entrypoint: expectedFields.entrypoint }
              : {}),
          };
          return Response.json(responsePayload, { status: 202 });
        }
        if (request.method === "DELETE") {
          requests.push({ method: request.method, path });
          return new Response(null, { status: 204 });
        }
        return Response.json({ endpoint: "127.0.0.1:44772" });
      },
    });

    const sandbox = await Sandbox.create({
      extensions: { poolRef },
      skipHealthCheck: true,
      connectionConfig: config,
      ...extraOptions,
    });
    t.after(() => sandbox.close());
    await sandbox.kill();

    assert.equal(sandbox.id, "allocated-id");
    assert.deepEqual(
      requests.map((r) => [r.method, r.path]),
      [
        ["POST", "/v1/sandboxes"],
        ["DELETE", "/v1/sandboxes/allocated-id"],
      ]
    );
    assert.deepEqual(requests[0].body, {
      extensions: { poolRef },
      timeout: DEFAULT_TIMEOUT_SECONDS,
      secureAccess: false,
      env: {},
      metadata: {},
      ...expectedFields,
    });
  });
}

for (const [name, createCall, missingField] of [
  [
    "image missing entrypoint",
    (config) => Sandbox.create({ image: "python:3.11", connectionConfig: config, skipHealthCheck: true }),
    "entrypoint",
  ],
  [
    "template with pool missing entrypoint",
    (config) =>
      Sandbox.createFromTemplate({
        templateId: "tpl",
        timeoutSeconds: 60,
        extensions: { poolRef: "pool" },
        connectionConfig: config,
        skipHealthCheck: true,
      }),
    "entrypoint",
  ],
  [
    "pool missing id",
    (config) => Sandbox.create({ extensions: { poolRef: "pool" }, connectionConfig: config, skipHealthCheck: true }),
    "id",
  ],
]) {
  test(`Sandbox.create rejects malformed 202 response (${name})`, async (t) => {
    const config = new ConnectionConfig({
      domain: "http://127.0.0.1:8080",
      disableMetrics: true,
    }).withTransportIfMissing();
    t.after(() => config.closeTransport());
    Object.defineProperty(config, "fetch", {
      value: async (input, init) => {
        const request = new Request(input, init);
        const path = new URL(request.url).pathname;
        assert.equal(request.method, "POST");
        assert.equal(path, "/v1/sandboxes");
        const payload = {
          id: "allocated-id",
          status: { state: "Running" },
          createdAt: "2026-01-01T00:00:00Z",
          entrypoint: [],
        };
        delete payload[missingField];
        return Response.json(payload, { status: 202 });
      },
    });

    await assert.rejects(createCall(config), new RegExp(`missing ${missingField}`));
  });
}

test("Sandbox defers egress endpoint lookup until first policy call and reuses stack", async () => {
  const { adapterFactory, endpointCalls, egressStackCalls } = createAdapterFactory();

  const sandbox = await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    skipHealthCheck: true,
  });

  assert.deepEqual(endpointCalls, [DEFAULT_EXECD_PORT]);
  assert.equal(egressStackCalls.length, 0);

  await Promise.all([
    sandbox.getEgressPolicy(),
    sandbox.patchEgressRules([{ action: "allow", target: "www.github.com" }]),
    sandbox.credentialVault.get(),
  ]);
  const vaultState = await sandbox.credentialVault.get();

  assert.deepEqual(endpointCalls, [DEFAULT_EXECD_PORT, DEFAULT_EGRESS_PORT]);
  assert.equal(egressStackCalls.length, 1);
  assert.equal(egressStackCalls[0].egressBaseUrl, `http://127.0.0.1:${DEFAULT_EGRESS_PORT}`);
  assert.deepEqual(egressStackCalls[0].endpointHeaders, { "x-port": String(DEFAULT_EGRESS_PORT) });
  assert.deepEqual(vaultState, { revision: 1, credentials: [], bindings: [] });
});

test("Sandbox.create accepts custom egress adapters without Credential Vault methods", async () => {
  const { adapterFactory } = createAdapterFactory({ includeCredentialVault: false });

  const sandbox = await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    skipHealthCheck: true,
  });

  assert.deepEqual(await sandbox.getEgressPolicy(), {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "pypi.org" }],
  });
  await assert.rejects(
    () => sandbox.credentialVault.get(),
    /Credential Vault is not available/
  );
});

test("Sandbox.create passes OSSFS volume to request", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    skipHealthCheck: true,
    volumes: [
      {
        name: "oss-data",
        ossfs: {
          bucket: "my-bucket",
          endpoint: "oss-cn-hangzhou.aliyuncs.com",
          version: "2.0",
          accessKeyId: "ak-id",
          accessKeySecret: "ak-secret",
        },
        mountPath: "/data",
        readOnly: false,
      },
    ],
  });

  assert.equal(recordedRequests.length, 1);
  assert.equal(recordedRequests[0].volumes.length, 1);
  assert.equal(recordedRequests[0].volumes[0].name, "oss-data");
  assert.equal(recordedRequests[0].volumes[0].ossfs.bucket, "my-bucket");
  assert.equal(recordedRequests[0].volumes[0].ossfs.endpoint, "oss-cn-hangzhou.aliyuncs.com");
});

test("Sandbox.create rejects volume with no backend", async () => {
  const { adapterFactory } = createAdapterFactory();

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig: { domain: "http://127.0.0.1:8080" },
      image: "python:3.12",
      skipHealthCheck: true,
      volumes: [{ name: "empty", mountPath: "/mnt" }],
    }),
    /must specify exactly one backend \(host, pvc, ossfs\)/
  );
});

test("Sandbox.create rejects volume with multiple backends", async () => {
  const { adapterFactory } = createAdapterFactory();

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig: { domain: "http://127.0.0.1:8080" },
      image: "python:3.12",
      skipHealthCheck: true,
      volumes: [
        {
          name: "conflicting",
          host: { path: "/tmp" },
          ossfs: {
            bucket: "b",
            endpoint: "e",
            accessKeyId: "id",
            accessKeySecret: "secret",
          },
          mountPath: "/mnt",
        },
      ],
    }),
    /must specify exactly one backend \(host, pvc, ossfs\)/
  );
});

test("Sandbox.create accepts host volume with windows drive path", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    skipHealthCheck: true,
    volumes: [{ name: "host-vol", host: { path: "D:/sandbox-mnt/ReMe" }, mountPath: "/mnt" }],
  });

  assert.equal(recordedRequests.length, 1);
  assert.equal(recordedRequests[0].volumes[0].host.path, "D:/sandbox-mnt/ReMe");
});

test("Sandbox.create rejects host volume with relative path", async () => {
  const { adapterFactory } = createAdapterFactory();

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig: { domain: "http://127.0.0.1:8080" },
      image: "python:3.12",
      skipHealthCheck: true,
      volumes: [{ name: "host-vol", host: { path: "relative/path" }, mountPath: "/mnt" }],
    }),
    /Host path must be an absolute path starting with '\/' or a Windows drive letter/
  );
});

test("Sandbox.create validates host path before transport initialization", async () => {
  const { adapterFactory } = createAdapterFactory();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  let transportInitialized = false;
  connectionConfig.withTransportIfMissing = () => {
    transportInitialized = true;
    throw new Error("transport initialized");
  };

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig,
      image: "python:3.12",
      skipHealthCheck: true,
      volumes: [{ name: "host-vol", host: { path: "relative/path" }, mountPath: "/mnt" }],
    }),
    /Host path must be an absolute path starting with '\/' or a Windows drive letter/
  );
  assert.equal(transportInitialized, false);
});

test("Sandbox.create treats null backends as absent", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    skipHealthCheck: true,
    volumes: [
      {
        name: "host-with-null-ossfs",
        host: { path: "/tmp" },
        ossfs: null,
        pvc: undefined,
        mountPath: "/mnt",
      },
    ],
  });

  assert.equal(recordedRequests.length, 1);
  assert.equal(recordedRequests[0].volumes[0].host.path, "/tmp");
});

test("Sandbox.create reports create metrics after ready", async () => {
  const { adapterFactory } = createAdapterFactory();
  adapterFactory.createExecdStack = () => ({
    commands: {},
    files: {},
    health: {
      async ping() {
        return true;
      },
    },
    metrics: {},
  });

  const metricsPosts = [];
  let connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
    apiKey: "test-key",
  });
  connectionConfig = connectionConfig.withTransportIfMissing();
  Object.defineProperty(connectionConfig, "fetch", {
    configurable: true,
    get() {
      return async (url, init) => {
        metricsPosts.push({ url: String(url), init });
        return { arrayBuffer: async () => new ArrayBuffer(0) };
      };
    },
  });

  await Sandbox.create({
    adapterFactory,
    connectionConfig,
    image: "python:3.12",
    readyTimeoutSeconds: 1,
  });

  await new Promise((r) => setTimeout(r, 30));
  assert.equal(metricsPosts.length, 1);
  assert.match(metricsPosts[0].url, /\/v1\/metrics\/events$/);
  const body = JSON.parse(metricsPosts[0].init.body);
  assert.equal(body.eventType, "sandbox.create");
  assert.equal(body.success, true);
  assert.equal(body.sandboxId, "sandbox-test-id");
  assert.equal(body.image, "python:3.12");
  assert.equal(body.sdkLanguage, undefined);
  assert.equal(body.sdkVersion, undefined);
  const headers = metricsPosts[0].init.headers || {};
  const ua = headers["User-Agent"] || headers["user-agent"] || "";
  assert.match(ua, /^OpenSandbox-JS-SDK\//);
});

for (const headerName of ["open-sandbox-api-key", "Open-Sandbox-Api-Key"]) {
  test(`Sandbox.create metrics preserves explicit ${headerName}`, async (t) => {
    const { adapterFactory } = createAdapterFactory();
    const config = new ConnectionConfig({
      domain: "http://127.0.0.1:8080",
      apiKey: "fallback-key",
      headers: { [headerName]: "explicit-key" },
    }).withTransportIfMissing();
    t.after(() => config.closeTransport());
    const requests = [];
    Object.defineProperty(config, "fetch", {
      get: () => async (url, init) => {
        requests.push(new Request(url, init));
        return new Response(null);
      },
    });
    const sandbox = await Sandbox.create({
      adapterFactory,
      connectionConfig: config,
      image: "python:3.12",
      skipHealthCheck: true,
    });
    t.after(() => sandbox.close());
    assert.equal(requests.length, 1);
    assert.match(requests[0].url, /\/metrics\/events$/);
    assert.equal(requests[0].headers.get("open-sandbox-api-key"), "explicit-key");
  });
}

test("Sandbox.create metrics failure does not change create error", async () => {
  const { adapterFactory } = createAdapterFactory();
  adapterFactory.createExecdStack = () => ({
    commands: {},
    files: {},
    health: {
      async ping() {
        throw new Error("unhealthy");
      },
    },
    metrics: {},
  });

  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
  });
  Object.defineProperty(connectionConfig, "fetch", {
    configurable: true,
    get() {
      return async () => {
        throw new Error("metrics down");
      };
    },
  });

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig,
      image: "python:3.12",
      readyTimeoutSeconds: 0.2,
      healthCheckPollingInterval: 50,
    }),
    /timed out|unhealthy|Sandbox/
  );
});

test("Sandbox.create readiness timeout omits network configuration hints", async () => {
  const { adapterFactory } = createAdapterFactory();
  adapterFactory.createExecdStack = () => ({
    commands: {},
    files: {},
    health: {
      async ping() {
        throw new Error("connect ECONNREFUSED");
      },
    },
    metrics: {},
  });

  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
    useServerProxy: false,
    disableMetrics: true,
  });

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig,
      image: "python:3.12",
      readyTimeoutSeconds: 0.2,
      healthCheckPollingInterval: 50,
    }),
    (err) => {
      const message = String(err && err.message);
      assert.match(message, /Sandbox health check timed out after/);
      assert.match(message, /domain=http:\/\/127\.0\.0\.1:8080, useServerProxy=false/);
      assert.match(message, /Last health check error: connect ECONNREFUSED/);
      assert.doesNotMatch(message, /consider enabling useServerProxy=true/i);
      assert.doesNotMatch(message, /Docker bridge|remote-network|\[docker\]\.host_ip/i);
      return true;
    }
  );
});

test("Sandbox.create readiness timeout does not overshoot by a polling interval", async () => {
  const { adapterFactory } = createAdapterFactory();
  adapterFactory.createExecdStack = () => ({
    commands: {},
    files: {},
    health: {
      async ping() {
        return false;
      },
    },
    metrics: {},
  });

  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
    disableMetrics: true,
  });

  const started = Date.now();
  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig,
      image: "python:3.12",
      readyTimeoutSeconds: 0.02,
      healthCheckPollingInterval: 2000,
    }),
    /Sandbox health check timed out after 0\.02s/
  );
  const elapsed = Date.now() - started;
  assert.ok(elapsed < 500, `expected timeout in ~20ms, took ${elapsed}ms`);
});

test("Sandbox.create metrics synchronous throw does not change create error", async () => {
  // Regression test: previously, payload/URL/headers construction and
  // `connectionConfig.fetch(...)` ran outside any try/catch in the reporter.
  // A synchronous throw from custom `fetch` (or an invalid base URL causing
  // `new URL(...)` inside fetch to throw synchronously) would replace the
  // original Sandbox.create failure. The reporter must swallow it.
  const { adapterFactory } = createAdapterFactory();
  adapterFactory.createExecdStack = () => ({
    commands: {},
    files: {},
    health: {
      async ping() {
        throw new Error("unhealthy");
      },
    },
    metrics: {},
  });

  let connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
  });
  // Materialize the transport-carrying config the same way Sandbox.create
  // does internally, so our fetch override actually reaches the reporter.
  connectionConfig = connectionConfig.withTransportIfMissing();
  Object.defineProperty(connectionConfig, "fetch", {
    configurable: true,
    get() {
      // NOTE: synchronous throw, not a rejected promise.
      return () => {
        throw new Error("metrics fetch synchronously broken");
      };
    },
  });

  await assert.rejects(
    Sandbox.create({
      adapterFactory,
      connectionConfig,
      image: "python:3.12",
      readyTimeoutSeconds: 0.2,
      healthCheckPollingInterval: 50,
    }),
    // The rejection must be the create failure (unhealthy/timed out),
    // NOT the telemetry error.
    (err) => {
      assert.doesNotMatch(String(err && err.message), /metrics fetch/);
      assert.match(
        String(err && err.message),
        /timed out|unhealthy|Sandbox/
      );
      return true;
    }
  );
});

test("Sandbox.create forwards lifecycle.idlePolicy", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();
  const idlePolicy = {
    idleTimeoutSeconds: 300,
    onIdle: "pause",
    wakeOnAccess: true,
    activeProbe: { port: 8080, path: "/active" },
  };

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    lifecycle: { idlePolicy },
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.deepEqual(recordedRequests[0].lifecycle, { idlePolicy });
});

test("Sandbox.create forwards lifecycle.renewalPolicy", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();
  const renewalPolicy = { extendSeconds: 3600 };

  await Sandbox.create({
    adapterFactory,
    connectionConfig: { domain: "http://127.0.0.1:8080" },
    image: "python:3.12",
    lifecycle: { renewalPolicy },
    skipHealthCheck: true,
  });

  assert.equal(recordedRequests.length, 1);
  assert.deepEqual(recordedRequests[0].lifecycle, { renewalPolicy });
});

test("Sandbox.create rejects an invalid renewal policy before allocating transport resources", async () => {
  // withTransportIfMissing must never run (same guard as the idlePolicy test).
  const guardedConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  guardedConfig.withTransportIfMissing = () => {
    throw new Error("transport must not be allocated for an invalid renewal policy");
  };
  for (const extendSeconds of [299, 86401, 3600.5, "3600"]) {
    await assert.rejects(
      Sandbox.create({
        adapterFactory: {
          createLifecycleStack() {
            throw new Error("lifecycle stack must not be built for an invalid renewal policy");
          },
        },
        connectionConfig: guardedConfig,
        image: "python:3.12",
        lifecycle: { renewalPolicy: { extendSeconds } },
        skipHealthCheck: true,
      }),
      /extendSeconds must be an integer between 300 and 86400/
    );
  }

  const { adapterFactory, recordedRequests } = createAdapterFactory();
  for (const extendSeconds of [300, 86400]) {
    await Sandbox.create({
      adapterFactory,
      connectionConfig: { domain: "http://127.0.0.1:8080" },
      image: "python:3.12",
      lifecycle: { renewalPolicy: { extendSeconds } },
      skipHealthCheck: true,
    });
  }
  assert.deepEqual(recordedRequests[0].lifecycle, { renewalPolicy: { extendSeconds: 300 } });
  assert.deepEqual(recordedRequests[1].lifecycle, { renewalPolicy: { extendSeconds: 86400 } });
});

test("Sandbox.create rejects an invalid idle policy before allocating transport resources", async () => {
  // Observe allocation order directly: withTransportIfMissing must never run.
  const guardedConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  guardedConfig.withTransportIfMissing = () => {
    throw new Error("transport must not be allocated for an invalid idle policy");
  };
  await assert.rejects(
    Sandbox.create({
      adapterFactory: {
        createLifecycleStack() {
          throw new Error("lifecycle stack must not be built for an invalid idle policy");
        },
      },
      connectionConfig: guardedConfig,
      image: "python:3.12",
      lifecycle: { idlePolicy: { idleTimeoutSeconds: 29, onIdle: "pause" } },
      skipHealthCheck: true,
    }),
    /idleTimeoutSeconds must be an integer/
  );

  for (const [idlePolicy, message] of [
    [{ idleTimeoutSeconds: 29, onIdle: "pause" }, /idleTimeoutSeconds must be an integer between 30 and 86400/],
    [{ idleTimeoutSeconds: 86401, onIdle: "pause" }, /idleTimeoutSeconds must be an integer between 30 and 86400/],
    [{ idleTimeoutSeconds: 300.5, onIdle: "pause" }, /idleTimeoutSeconds must be an integer between 30 and 86400/],
    [{ idleTimeoutSeconds: 300 }, /onIdle is required when idleTimeoutSeconds is set/],
    [{ onIdle: "pause" }, /onIdle must be omitted when idleTimeoutSeconds is omitted/],
    [{ idleTimeoutSeconds: 300, onIdle: "terminate" }, /onIdle must be "pause"/],
    [{ wakeOnAccess: false, activeProbe: { port: 8080, path: "/active" } }, /activeProbe requires idleTimeoutSeconds/],
    [{ idleTimeoutSeconds: 300, onIdle: "pause", activeProbe: { port: 0, path: "/active" } }, /port must be an integer between 1 and 65535/],
    [{ idleTimeoutSeconds: 300, onIdle: "pause", activeProbe: { port: 8080, path: "active" } }, /path must be an absolute HTTP path/],
    [{ idleTimeoutSeconds: 300, onIdle: "pause", activeProbe: { port: 8080, path: "/a b" } }, /path must not contain whitespace/],
    [{ idleTimeoutSeconds: 300, onIdle: "pause", activeProbe: { port: 8080, path: "/active", timeoutSeconds: 11 } }, /timeoutSeconds must be an integer between 1 and 10/],
  ]) {
    await assert.rejects(
      Sandbox.create({
        adapterFactory: {
          createLifecycleStack() {
            throw new Error("transport must not be allocated for an invalid idle policy");
          },
        },
        connectionConfig: { domain: "http://127.0.0.1:8080" },
        image: "python:3.12",
        lifecycle: { idlePolicy },
        skipHealthCheck: true,
      }),
      message
    );
  }
});

test("Sandbox.create accepts idle policy boundaries and wake-only shapes", async () => {
  const { adapterFactory, recordedRequests } = createAdapterFactory();

  const policies = [
    // Valid timeout boundaries.
    { idleTimeoutSeconds: 30, onIdle: "pause" },
    { idleTimeoutSeconds: 86400, onIdle: "pause" },
    // Wake-only shapes: never auto-paused, wakes on access.
    {},
    { wakeOnAccess: false },
    // Probe boundaries.
    {
      idleTimeoutSeconds: 300,
      onIdle: "pause",
      activeProbe: { port: 1, path: "/active" },
    },
    {
      idleTimeoutSeconds: 300,
      onIdle: "pause",
      activeProbe: { port: 65535, path: "/active", timeoutSeconds: 1 },
    },
    {
      idleTimeoutSeconds: 300,
      onIdle: "pause",
      activeProbe: { port: 8080, path: "/active", timeoutSeconds: 10 },
    },
  ];

  for (const idlePolicy of policies) {
    await Sandbox.create({
      adapterFactory,
      connectionConfig: { domain: "http://127.0.0.1:8080" },
      image: "python:3.12",
      lifecycle: { idlePolicy },
      skipHealthCheck: true,
    });
  }

  assert.equal(recordedRequests.length, policies.length);
  for (let i = 0; i < policies.length; i++) {
    assert.deepEqual(
      recordedRequests[i].lifecycle,
      { idlePolicy: policies[i] },
      `policy #${i} should be forwarded as-is`
    );
  }
});
