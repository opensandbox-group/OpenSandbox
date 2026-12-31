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

import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { Sandbox, SandboxApiException } from "@alibaba-group/opensandbox";
import type { IsolationSession, IsolatedRunStatus, OutputMessage } from "@alibaba-group/opensandbox";
import { createConnectionConfig, getSandboxImage } from "./base_e2e.js";

async function waitForBackgroundRun(
  session: IsolationSession,
  runId: string,
  timeoutMs = 30_000,
): Promise<IsolatedRunStatus> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const status = await session.getRunStatus(runId);
    if (!status.running) {
      return status;
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`background run ${runId} did not finish within ${timeoutMs}ms`);
}

// Thin JS/TS SDK transport and serialization contract tests for /v1/isolated/*.
// Exhaustive bwrap kernel isolation and overlay/bind matrices run in tests/python.
describe("IsolatedSession SDK Contract E2E", () => {
  let sandbox: Sandbox;

  beforeAll(async () => {
    sandbox = await Sandbox.create({
      image: getSandboxImage(),
      connectionConfig: createConnectionConfig(),
      extensions: { "bootstrap.execd.isolation": "enable" },
    });

    const caps = await sandbox.isolation.capabilities();
    if (!caps.available) {
      throw new Error(`Isolation NOT available: ${caps.message ?? "unknown reason"}`);
    }
  }, 120_000);

  afterAll(async () => {
    if (sandbox) {
      await sandbox.kill().catch(() => undefined);
      await sandbox.close().catch(() => undefined);
    }
  });

  it("lifecycle, attach, list, and delete", async () => {
    const created = await sandbox.isolation.create({
      workspace: { path: "/tmp", mode: "rw" },
    });
    expect(created.sessionId).toBeTruthy();
    expect((await created.get()).status).toBe("active");

    await created.run("printf 'js-attached' > /tmp/js-iso-attach.txt");

    const attached = await sandbox.isolation.attach(created.sessionId);
    expect(attached.sessionId).toBe(created.sessionId);
    expect(attached.info.workspace?.path).toBe("/tmp");

    const listed = await sandbox.isolation.list();
    expect(listed.some((s) => s.session_id === created.sessionId)).toBe(true);

    const readExec = await attached.run("cat /tmp/js-iso-attach.txt");
    expect(readExec.logs.stdout.map((m) => m.text).join("")).toBe("js-attached");

    await attached.delete();

    await expect(
      sandbox.isolation.attach("00000000-0000-0000-0000-000000000000"),
    ).rejects.toBeInstanceOf(SandboxApiException);
  });

  it("foreground SSE handlers and background cursor logs", async () => {
    const session = await sandbox.isolation.create({
      workspace: { path: "/tmp", mode: "rw" },
    });
    try {
      const streamed: string[] = [];
      const fg = await session.run(
        'printf "js-fg-%s" "$ISO_VAR"',
        { envs: { ISO_VAR: "ok" } },
        {
          onStdout: (msg: OutputMessage) => {
            streamed.push(msg.text);
          },
        },
      );
      expect(fg.logs.stdout.map((m) => m.text).join("")).toBe("js-fg-ok");
      expect(streamed.join("")).toContain("js-fg-ok");

      const bg = await session.runBackground("printf 'js-bg-ok\\n'");
      expect(bg.run_id).toBeTruthy();
      const status = await waitForBackgroundRun(session, bg.run_id);
      expect(status.running).toBe(false);
      expect(status.exit_code).toBe(0);

      const logs = await session.getRunLogs(bg.run_id, 0);
      expect(logs.text).toContain("js-bg-ok");
      expect(logs.cursor).toBeGreaterThan(0);

      const tail = await session.getRunLogs(bg.run_id, logs.cursor);
      expect(tail.text).toBe("");
      expect(tail.cursor).toBe(logs.cursor);
    } finally {
      await session.delete();
    }
  });

  it("files upload, readFile, and listDirectory", async () => {
    const session = await sandbox.isolation.create({
      workspace: { path: "/tmp", mode: "rw" },
    });
    try {
      const dirPath = `/tmp/js_iso_files_${Date.now()}`;
      const filePath = `${dirPath}/payload.txt`;
      await session.files.createDirectories([{ path: dirPath, mode: 755 }]);
      await session.files.writeFiles([{ path: filePath, data: "js-isolated-content" }]);

      const content = await session.files.readFile(filePath, { encoding: "utf-8" });
      expect(content).toBe("js-isolated-content");

      const entries = await session.files.listDirectory({ path: dirPath, depth: 1 });
      expect(entries.some((e) => e.path.endsWith("payload.txt"))).toBe(true);

      await session.files.deleteFiles([filePath]);
    } finally {
      await session.delete();
    }
  });
});
