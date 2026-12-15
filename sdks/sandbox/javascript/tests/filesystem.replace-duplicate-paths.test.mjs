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

import { InvalidArgumentException } from "../dist/index.js";
import {
  FilesystemAdapter,
  IsolatedFilesystemAdapter,
  createExecdClient,
} from "../dist/internal.js";

const baseUrl = "http://execd.test";

function recordingAdapters() {
  const bodies = [];
  const fetch = async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    bodies.push(JSON.parse(await request.text()));
    return new Response(JSON.stringify({ "/workspace/app.py": { replacedCount: 1 } }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  };
  const opts = { baseUrl, fetch };
  return {
    bodies,
    execd: new FilesystemAdapter(createExecdClient(opts), opts),
    isolated: new IsolatedFilesystemAdapter(createExecdClient(opts), { ...opts, sessionId: "s1" }),
  };
}

const duplicateEntries = [
  { path: "/workspace/app.py", oldContent: "foo", newContent: "bar" },
  { path: "/workspace/app.py", oldContent: "x = 1", newContent: "x = 2" },
];

for (const kind of ["execd", "isolated"]) {
  for (const method of ["replaceContents", "replaceContentsDetailed"]) {
    test(`${kind} ${method} rejects two entries for one path without sending`, async () => {
      const adapters = recordingAdapters();
      await assert.rejects(
        adapters[kind][method](duplicateEntries),
        (err) => err instanceof InvalidArgumentException && err.message.includes("/workspace/app.py"),
      );
      assert.deepEqual(adapters.bodies, []);
    });
  }

  test(`${kind} replaceContents sends one item per distinct path`, async () => {
    const adapters = recordingAdapters();
    await adapters[kind].replaceContents([
      { path: "/a", oldContent: "1", newContent: "2" },
      { path: "/b", oldContent: "3", newContent: "4" },
    ]);
    assert.deepEqual(adapters.bodies, [{ "/a": { old: "1", new: "2" }, "/b": { old: "3", new: "4" } }]);
  });
}
