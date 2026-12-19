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

import { ConnectionConfig, SandboxManager } from "../dist/index.js";

function createSandboxesStub() {
  const calls = [];
  const sandboxes = {
    async listSandboxes(filter) {
      calls.push({ method: "listSandboxes", args: [filter] });
      return { items: [{ id: "sbx-1" }] };
    },
    async patchSandboxMetadata(sandboxId, patch) {
      calls.push({ method: "patchSandboxMetadata", args: [sandboxId, patch] });
      return { id: sandboxId, metadata: { team: "platform" } };
    },
    async getSandbox(sandboxId) {
      calls.push({ method: "getSandbox", args: [sandboxId] });
      return { id: sandboxId };
    },
    async deleteSandbox(sandboxId) {
      calls.push({ method: "deleteSandbox", args: [sandboxId] });
    },
    async pauseSandbox(sandboxId) {
      calls.push({ method: "pauseSandbox", args: [sandboxId] });
    },
    async resumeSandbox(sandboxId) {
      calls.push({ method: "resumeSandbox", args: [sandboxId] });
    },
    async renewSandboxExpiration(sandboxId, body) {
      calls.push({ method: "renewSandboxExpiration", args: [sandboxId, body] });
      return { expiresAt: body.expiresAt === null ? null : new Date(body.expiresAt) };
    },
    async createSnapshot(sandboxId, body) {
      calls.push({ method: "createSnapshot", args: [sandboxId, body] });
      return { id: "snap-1", sandboxId, status: { state: "Creating" }, createdAt: new Date() };
    },
    async getSnapshot(snapshotId) {
      calls.push({ method: "getSnapshot", args: [snapshotId] });
      return { id: snapshotId };
    },
    async listSnapshots(filter) {
      calls.push({ method: "listSnapshots", args: [filter] });
      return { items: [{ id: "snap-1" }] };
    },
    async deleteSnapshot(snapshotId) {
      calls.push({ method: "deleteSnapshot", args: [snapshotId] });
    },
  };
  return { sandboxes, calls };
}

test("SandboxManager delegates lifecycle operations and closes its transport", async () => {
  const { sandboxes, calls } = createSandboxesStub();
  const originalClose = ConnectionConfig.prototype.closeTransport;
  let closeCalls = 0;
  // The manager owns the transport it initialized from an uninitialized config.
  ConnectionConfig.prototype.closeTransport = async function () {
    closeCalls += 1;
  };

  const manager = SandboxManager.create({
    adapterFactory: {
      createLifecycleStack() {
        return { sandboxes };
      },
    },
  });

  const list = await manager.listSandboxInfos({
    states: ["Running"],
    metadata: { team: "sdk" },
    page: 2,
    pageSize: 5,
  });
  assert.equal(list.items[0].id, "sbx-1");

  const info = await manager.getSandboxInfo("sbx-42");
  assert.equal(info.id, "sbx-42");

  const patched = await manager.patchSandboxMetadata("sbx-42", {
    team: "platform",
    old: null,
  });
  assert.equal(patched.metadata.team, "platform");

  await manager.pauseSandbox("sbx-42");
  await manager.resumeSandbox("sbx-42");
  await manager.killSandbox("sbx-42");
  const renewed = await manager.renewSandbox("sbx-42", 30);
  assert.ok(renewed.expiresAt instanceof Date);
  const snapshot = await manager.createSnapshot("sbx-42", { name: "before-upgrade", mode: "rootfsOnly" });
  assert.equal(snapshot.id, "snap-1");
  assert.deepEqual(
    calls.find((entry) => entry.method === "createSnapshot").args,
    ["sbx-42", { name: "before-upgrade", mode: "rootfsOnly" }],
  );
  const snapshots = await manager.listSnapshots({
    sandboxId: "sbx-42",
    name: "toolchain:node@rev-1",
    states: ["Ready"],
  });
  assert.equal(snapshots.items[0].id, "snap-1");
  const loadedSnapshot = await manager.getSnapshot("snap-1");
  assert.equal(loadedSnapshot.id, "snap-1");
  await manager.deleteSnapshot("snap-1");
  await manager.close();

  assert.deepEqual(
    calls.map((entry) => entry.method),
    [
      "listSandboxes",
      "getSandbox",
      "patchSandboxMetadata",
      "pauseSandbox",
      "resumeSandbox",
      "deleteSandbox",
      "renewSandboxExpiration",
      "createSnapshot",
      "listSnapshots",
      "getSnapshot",
      "deleteSnapshot",
    ],
  );
  assert.deepEqual(calls[0].args[0], {
    states: ["Running"],
    metadata: { team: "sdk" },
    page: 2,
    pageSize: 5,
  });
  assert.deepEqual(calls[2].args, ["sbx-42", { team: "platform", old: null }]);
  assert.equal(calls[6].args[0], "sbx-42");
  assert.ok(typeof calls[6].args[1].expiresAt === "string");
  assert.ok(Number.isFinite(Date.parse(calls[6].args[1].expiresAt)));
  assert.deepEqual(calls[7].args, ["sbx-42", { name: "before-upgrade", mode: "rootfsOnly" }]);
  assert.deepEqual(calls[8].args[0], {
    sandboxId: "sbx-42",
    name: "toolchain:node@rev-1",
    states: ["Ready"],
  });
  assert.equal(calls[9].args[0], "snap-1");
  assert.equal(calls[10].args[0], "snap-1");
  assert.equal(closeCalls, 1);
  ConnectionConfig.prototype.closeTransport = originalClose;
});

test("SandboxManager.close leaves caller-initialized transports open", async () => {
  const { sandboxes } = createSandboxesStub();
  // Caller-initialized configs may back other SDK resources.
  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
  }).withTransportIfMissing();
  let closeCalls = 0;
  connectionConfig.closeTransport = async () => {
    closeCalls += 1;
  };

  const manager = SandboxManager.create({
    connectionConfig,
    adapterFactory: {
      createLifecycleStack() {
        return { sandboxes };
      },
    },
  });
  await manager.close();

  assert.equal(closeCalls, 0);
  await connectionConfig.closeTransport();
});

test("SandboxManager.renewSandbox supports null and rejects invalid timeoutSeconds", async () => {
  const { sandboxes, calls } = createSandboxesStub();
  const manager = SandboxManager.create({
    adapterFactory: {
      createLifecycleStack() {
        return { sandboxes };
      },
    },
  });

  try {
    const cleared = await manager.renewSandbox("sbx-42", null);
    assert.equal(cleared.expiresAt, null);
    assert.deepEqual(calls, [
      { method: "renewSandboxExpiration", args: ["sbx-42", { expiresAt: null }] },
    ]);

    for (const invalid of [0, -5, Number.NaN, Number.POSITIVE_INFINITY, Number.NEGATIVE_INFINITY]) {
      await assert.rejects(
        manager.renewSandbox("sbx-42", invalid),
        /timeoutSeconds must be a positive finite number or null/,
      );
    }
    assert.equal(calls.length, 1);
  } finally {
    await manager.close();
  }
});
