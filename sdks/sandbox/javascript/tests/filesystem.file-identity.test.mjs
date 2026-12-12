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

import { FilesystemAdapter, createExecdClient } from "../dist/internal.js";

const BASE_URL = "http://127.0.0.1:8080";

const apiFileInfo = {
  path: "/workspace/file.txt",
  type: "file",
  size: 7,
  modified_at: "2025-11-16T14:30:45Z",
  created_at: "2025-11-16T14:30:45Z",
  changed_at: "2025-11-16T14:31:02.123456789Z",
  inode: 1048602,
  device: 2049,
  owner: "root",
  group: "root",
  mode: 644,
};

function createAdapter(responseBody) {
  const fetchImpl = async () =>
    new Response(JSON.stringify(responseBody), {
      status: 200,
      headers: { "content-type": "application/json" },
    });
  const client = createExecdClient({ baseUrl: BASE_URL, fetch: fetchImpl });
  return new FilesystemAdapter(client, { baseUrl: BASE_URL, fetch: fetchImpl });
}

function assertIdentity(info) {
  assert.equal(info.inode, 1048602);
  assert.equal(info.device, 2049);
  assert.ok(info.changedAt instanceof Date);
  assert.equal(info.changedAt.toISOString(), "2025-11-16T14:31:02.123Z");
  assert.equal(info.changed_at, undefined, "the wire name is mapped, not passed through");
}

test("file info carries the entry's identity", async () => {
  const adapter = createAdapter({ [apiFileInfo.path]: apiFileInfo });

  const infos = await adapter.getFileInfo([apiFileInfo.path]);

  assertIdentity(infos[apiFileInfo.path]);
});

test("search and directory listing carry the entries' identity", async () => {
  const adapter = createAdapter([apiFileInfo]);

  const [found] = await adapter.search({ path: "/workspace", pattern: "*.txt" });
  const [listed] = await adapter.listDirectory({ path: "/workspace" });

  assertIdentity(found);
  assertIdentity(listed);
});

test("file info without identity leaves it undefined", async () => {
  const { changed_at: _changedAt, inode: _inode, device: _device, ...withoutIdentity } = apiFileInfo;
  const adapter = createAdapter({ [apiFileInfo.path]: withoutIdentity });

  const info = (await adapter.getFileInfo([apiFileInfo.path]))[apiFileInfo.path];

  assert.equal(info.changedAt, undefined);
  assert.equal(info.inode, undefined);
  assert.equal(info.device, undefined);
});
