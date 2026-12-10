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

import { FilesystemAdapter, IsolatedFilesystemAdapter, createExecdClient } from "../dist/internal.js";

const BASE_URL = "http://127.0.0.1:8080";

function createAdapters(capture) {
  const fetchImpl = async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    capture.contentType = request.headers.get("content-type");
    capture.body = await request.text();
    return new Response("{}", {
      status: 200,
      headers: { "content-type": "application/json" },
    });
  };
  const opts = { baseUrl: BASE_URL, fetch: fetchImpl };
  return {
    ordinary: new FilesystemAdapter(createExecdClient(opts), opts),
    isolated: new IsolatedFilesystemAdapter(createExecdClient(opts), { ...opts, sessionId: "s1" }),
  };
}

async function* streamOf(text) {
  yield new TextEncoder().encode(text);
}

async function uploadMetadata(adapterName, entry) {
  const capture = {};
  await createAdapters(capture)[adapterName].writeFiles([entry]);
  const form = await new Response(capture.body, {
    headers: { "content-type": capture.contentType },
  }).formData();
  return JSON.parse(await form.get("metadata").text());
}

for (const adapterName of ["ordinary", "isolated"]) {
  for (const [dataName, data] of [
    ["in-memory", () => "hello"],
    ["streamed", () => streamOf("hello")],
  ]) {
    test(`${adapterName} ${dataName} upload sends replaceSymlink as replace_symlink`, async () => {
      const metadata = await uploadMetadata(adapterName, {
        path: "/workspace/link",
        data: data(),
        replaceSymlink: true,
      });

      assert.equal(metadata.path, "/workspace/link");
      assert.equal(metadata.replace_symlink, true);
    });

    test(`${adapterName} ${dataName} upload leaves replace_symlink out by default`, async () => {
      const metadata = await uploadMetadata(adapterName, { path: "/workspace/file", data: data() });

      assert.equal("replace_symlink" in metadata, false);
    });
  }
}
