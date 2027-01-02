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

import { SandboxApiException } from "../dist/index.js";
import {
  FilesystemAdapter,
  IsolatedFilesystemAdapter,
  createExecdClient,
} from "../dist/internal.js";

const baseUrl = "http://execd.test";
const errorBody = JSON.stringify({ code: "FILE_NOT_FOUND", message: "file not found: /missing" });

function adapters(fetch) {
  const opts = { baseUrl, fetch };
  return {
    execd: new FilesystemAdapter(createExecdClient(opts), opts),
    isolated: new IsolatedFilesystemAdapter(createExecdClient(opts), { ...opts, sessionId: "s1" }),
  };
}

const operations = {
  deleteFiles: (files) => files.deleteFiles(["/tmp/a"]),
  createDirectories: (files) => files.createDirectories([{ path: "/tmp/d", mode: 755 }]),
  deleteDirectories: (files) => files.deleteDirectories(["/tmp/d"]),
  setPermissions: (files) => files.setPermissions([{ path: "/tmp/a", mode: 644 }]),
  moveFiles: (files) => files.moveFiles([{ src: "/tmp/a", dest: "/tmp/b" }]),
};

for (const kind of ["execd", "isolated"]) {
  for (const [name, run] of Object.entries(operations)) {
    // execd answers these with a bodyless 200. A proxy that re-frames it as
    // chunked drops Content-Length: 0, which is what an empty Response has here.
    test(`${kind} ${name} accepts a 200 with an empty body and no Content-Length`, async () => {
      let calls = 0;
      const files = adapters(async () => {
        calls += 1;
        return new Response("", {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      })[kind];

      await run(files);
      assert.equal(calls, 1);
    });

    test(`${kind} ${name} keeps the server error code`, async () => {
      const files = adapters(
        async () =>
          new Response(errorBody, {
            status: 404,
            headers: { "Content-Type": "application/json", "x-request-id": "req-1" },
          }),
      )[kind];

      await assert.rejects(run(files), (err) => {
        assert.ok(err instanceof SandboxApiException);
        assert.equal(err.statusCode, 404);
        assert.equal(err.requestId, "req-1");
        assert.equal(err.error.code, "FILE_NOT_FOUND");
        assert.equal(err.message, "file not found: /missing");
        return true;
      });
    });
  }
}
