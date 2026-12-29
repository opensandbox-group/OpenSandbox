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

import { CommandsAdapter, createExecdClient } from "../dist/internal.js";
import { SandboxApiException, SandboxException } from "../dist/index.js";

function createAdapter(responseBody, opts = {}) {
  const fetchImpl = async () =>
    new Response(responseBody, {
      status: 200,
      headers: { "content-type": "text/event-stream" },
    });

  return new CommandsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:8080",
      fetch: fetchImpl,
      headers: opts.headers,
    },
  );
}

for (const explicitExitCode of [false, true]) {
  test(`CommandsAdapter.run populates complete and exitCode for successful foreground commands (explicit exit code: ${explicitExitCode})`, async () => {
    const adapter = createAdapter(
      [
        'data: {"type":"init","text":"cmd-1","timestamp":1}',
        'data: {"type":"stdout","text":"hi","timestamp":2}',
        `data: ${JSON.stringify({ type: "execution_complete", timestamp: 3, execution_time: 4, ...(explicitExitCode ? { exit_code: 0 } : {}) })}`,
        "",
      ].join("\n"),
    );

    const execution = await adapter.run("echo hi");

    assert.equal(execution.id, "cmd-1");
    assert.equal(execution.logs.stdout[0].text, "hi");
    assert.equal(execution.complete?.executionTimeMs, 4);
    assert.equal(execution.exitCode, 0);
  });
}

test("CommandsAdapter.run rejects background EOF after init and reports the command ID", async () => {
  const adapter = createAdapter('data: {"type":"init","text":"exec-bg","timestamp":1}\n\n');

  await assert.rejects(adapter.run("sleep 30", { background: true }), (error) => {
    assert.ok(error instanceof SandboxException);
    assert.equal(error.error.code, "COMMAND_STREAM_INCOMPLETE");
    assert.equal(error.executionId, "exec-bg");
    assert.match(error.message, /exec-bg/);
    return true;
  });
});

test("CommandsAdapter.run returns the background startup error", async () => {
  const adapter = createAdapter(
    'data: {"type":"error","error":{"ename":"RuntimeError","evalue":"failed to start"},"timestamp":1}\n\n',
  );

  const execution = await adapter.run("sleep 30", { background: true });

  assert.equal(execution.error?.name, "RuntimeError");
  assert.equal(execution.error?.value, "failed to start");
  assert.equal(execution.exitCode, undefined);
});

test("CommandsAdapter.run rejects foreground EOF without a terminal event", async () => {
  const adapter = createAdapter('data: {"type":"stdout","text":"partial"}\n\n');

  await assert.rejects(adapter.run("echo test"), (error) => {
    assert.ok(error instanceof SandboxException);
    assert.equal(error.error.code, "COMMAND_STREAM_INCOMPLETE");
    return true;
  });
});

test("CommandsAdapter.run infers non-zero exitCode from final error state", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"cmd-2","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"7","traceback":["exit status 7"]},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.run("exit 7");

  assert.equal(execution.id, "cmd-2");
  assert.equal(execution.error?.value, "7");
  assert.equal(execution.complete, undefined);
  assert.equal(execution.exitCode, 7);
});

test("CommandsAdapter.run keeps exitCode null when error value is empty", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"cmd-3","timestamp":1}',
      'data: {"type":"execution_complete","timestamp":2,"execution_time":4}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"","traceback":["failed"]},"timestamp":3}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.run("bad command");

  assert.equal(execution.id, "cmd-3");
  assert.equal(execution.error?.value, "");
  assert.equal(execution.complete?.executionTimeMs, 4);
  assert.equal(execution.exitCode, null);
});

function createEarlyCloseStream() {
  // Delivers the two SSE chunks one read() at a time, then errors on the
  // next pull — simulating a peer that closes the connection right after
  // execution_complete, before the chunked terminator arrives (#1528).
  const encoder = new TextEncoder();
  const chunks = [
    'data: {"type":"init","text":"cmd-bg","timestamp":1}\n\n',
    'data: {"type":"execution_complete","timestamp":2,"execution_time":3}\n\n',
  ].map((chunk) => encoder.encode(chunk));
  let index = 0;
  return new ReadableStream({
    pull(controller) {
      if (index < chunks.length) {
        controller.enqueue(chunks[index]);
        index += 1;
        return;
      }
      controller.error(new Error("peer closed connection early"));
    },
  });
}

test("CommandsAdapter.run breaks on execution_complete for background commands", async () => {
  const fetchImpl = async () =>
    new Response(createEarlyCloseStream(), {
      status: 200,
      headers: { "content-type": "text/event-stream" },
    });

  const adapter = new CommandsAdapter(
    {},
    { baseUrl: "http://127.0.0.1:8080", fetch: fetchImpl },
  );

  const execution = await adapter.run("sleep 1", { background: true });

  assert.equal(execution.id, "cmd-bg");
  assert.equal(execution.complete?.executionTimeMs, 3);
  assert.equal(execution.exitCode, undefined);
});

test("CommandsAdapter.run still surfaces stream errors for foreground commands", async () => {
  const fetchImpl = async () =>
    new Response(createEarlyCloseStream(), {
      status: 200,
      headers: { "content-type": "text/event-stream" },
    });

  const adapter = new CommandsAdapter(
    {},
    { baseUrl: "http://127.0.0.1:8080", fetch: fetchImpl },
  );

  await assert.rejects(() => adapter.run("sleep 1"));
});

test("CommandsAdapter.run cancels the reader when a background command breaks early", async () => {
  // The stream never signals `done` or errors on its own past
  // execution_complete -- it simply stops delivering data, the way a
  // peer that never sends the chunked terminator would behave. If the
  // completion break left the reader un-cancelled, the stream's `cancel`
  // hook would never fire and the body would stay locked indefinitely.
  let cancelled = false;
  const encoder = new TextEncoder();
  const chunks = [
    'data: {"type":"init","text":"cmd-cancel","timestamp":1}\n\n',
    'data: {"type":"execution_complete","timestamp":2,"execution_time":3}\n\n',
  ].map((chunk) => encoder.encode(chunk));
  let index = 0;
  const stream = new ReadableStream({
    pull(controller) {
      if (index < chunks.length) {
        controller.enqueue(chunks[index]);
        index += 1;
      }
      // Beyond the known chunks: no-op. The underlying source never
      // closes or errors the stream by itself.
    },
    cancel() {
      cancelled = true;
    },
  });

  const fetchImpl = async () =>
    new Response(stream, {
      status: 200,
      headers: { "content-type": "text/event-stream" },
    });

  const adapter = new CommandsAdapter(
    {},
    { baseUrl: "http://127.0.0.1:8080", fetch: fetchImpl },
  );

  const execution = await adapter.run("sleep 1", { background: true });

  assert.equal(execution.id, "cmd-cancel");
  assert.equal(cancelled, true);
});

test("CommandsAdapter.runInSession sends command and timeout fields", async () => {
  let requestBody;
  const fetchImpl = async (url, init) => {
    requestBody = JSON.parse(init.body);
    assert.equal(url, "http://127.0.0.1:8080/session/sess-1/run");
    return new Response(
      [
        'data: {"type":"stdout","text":"ok","timestamp":1}',
        'data: {"type":"execution_complete","timestamp":2,"execution_time":3}',
        "",
      ].join("\n"),
      {
        status: 200,
        headers: { "content-type": "text/event-stream" },
      },
    );
  };

  const adapter = new CommandsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:8080",
      fetch: fetchImpl,
    },
  );

  const execution = await adapter.runInSession("sess-1", "pwd", {
    workingDirectory: "/var",
    timeoutSeconds: 5,
  });

  assert.deepEqual(requestBody, {
    command: "pwd",
    cwd: "/var",
    timeout: 5000,
  });
  assert.equal(execution.logs.stdout[0].text, "ok");
  assert.equal(execution.exitCode, 0);
});

test("CommandsAdapter.runInSession infers non-zero exitCode from final error state", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"sess-cmd-2","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"7","traceback":["exit status 7"]},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.runInSession("sess-2", "exit 7");

  assert.equal(execution.id, "sess-cmd-2");
  assert.equal(execution.error?.value, "7");
  assert.equal(execution.complete, undefined);
  assert.equal(execution.exitCode, 7);
});

test("CommandsAdapter.run propagates error.exit_code and prefers it over evalue", async () => {
  // evalue and exit_code deliberately disagree so the evalue fallback cannot satisfy the test.
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"cmd-exit","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"9","traceback":["exit status 3"],"exit_code":3},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.run("exit 3");

  assert.equal(execution.error?.exitCode, 3);
  assert.equal(execution.exitCode, 3);
});

for (const [name, value, traceback, exitCode] of [
  ["CommandExecError", "signal: terminated", ["signal: terminated"], -1],
  ["CommandTimeout", "-1", ["signal: terminated"], -1],
  ["CommandTimeout", "137", ["exit status 137"], 137],
]) {
  for (const inSession of [false, true]) {
    test(`CommandsAdapter preserves ${name} fields: exitCode=${exitCode}, inSession=${inSession}`, async () => {
      const error = { ename: name, evalue: value, traceback, exit_code: exitCode };
      const adapter = createAdapter(
        `data: ${JSON.stringify({ type: "error", error, timestamp: 2 })}\n\n`,
      );

      const execution = inSession
        ? await adapter.runInSession("sess-error", "cmd")
        : await adapter.run("cmd");

      assert.equal(execution.error?.name, name);
      assert.equal(execution.error?.value, value);
      assert.deepEqual(execution.error?.traceback, traceback);
      assert.equal(execution.error?.exitCode, exitCode);
      assert.equal(execution.exitCode, exitCode);
      assert.equal(execution.complete, undefined);
    });
  }
}

test("CommandsAdapter.run leaves exitCode null for start failures without exit_code", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"cmd-start","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"fork/exec /bin/sh: argument list too long","traceback":["fork/exec /bin/sh: argument list too long"]},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.run("huge");

  assert.equal(execution.error?.exitCode, undefined);
  assert.equal(execution.exitCode, null);
});

test("CommandsAdapter.runInSession propagates error.exit_code", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"sess-exit","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"signal: killed","traceback":["signal: killed"],"exit_code":-1},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.runInSession("sess-3", "kill -KILL $$");

  assert.equal(execution.error?.exitCode, -1);
  assert.equal(execution.exitCode, -1);
});

test("CommandsAdapter.run ignores a non-integer exit_code and falls back to evalue", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"cmd-frac","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"7","traceback":["exit status 7"],"exit_code":3.5},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.run("exit 7");

  assert.equal(execution.error?.exitCode, undefined);
  assert.equal(execution.exitCode, 7);
});

test("CommandsAdapter.run ignores a string exit_code and leaves exitCode null without a numeric evalue", async () => {
  const adapter = createAdapter(
    [
      'data: {"type":"init","text":"cmd-str","timestamp":1}',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"signal: killed","traceback":["signal: killed"],"exit_code":"3"},"timestamp":2}',
      "",
    ].join("\n"),
  );

  const execution = await adapter.run("kill -KILL $$");

  assert.equal(execution.error?.exitCode, undefined);
  assert.equal(execution.exitCode, null);
});

test("execd client error message carries unstructured JSON error body", async () => {
  const adapter = new CommandsAdapter(
    createExecdClient({
      baseUrl: "http://127.0.0.1:8080",
      fetch: async () =>
        new Response(JSON.stringify({ error: "invalid parameter" }), {
          status: 400,
          headers: { "content-type": "application/json" },
        }),
    }),
    {},
  );

  await assert.rejects(
    () => adapter.getCommandStatus("exec-1"),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.match(err.message, /invalid parameter/);
      return true;
    },
  );
});

test("native argv preserves literals and execution options", async () => {
  const argv = ["tool", "", "a b", "$HOME", "x'y", "中文"];
  for (const background of [false, true]) {
    let body;
    const adapter = new CommandsAdapter({}, {
      baseUrl: "http://localhost",
      fetch: async (_url, init) => {
        body = JSON.parse(init.body);
        return new Response('data: {"type":"execution_complete"}\n\n', {headers: {"content-type": "text/event-stream"}});
      },
    });
    await adapter.run(argv, {background, workingDirectory: "$DIR", envs: {DIR: "/tmp"}, timeoutSeconds: 2});
    assert.deepEqual(body, {argv, background, cwd: "$DIR", envs: {DIR: "/tmp"}, timeout: 2000});
    await assert.rejects(adapter.run([]), /argv/);
    await assert.rejects(adapter.run(["tool", "\0"]), /argv/);
  }
});

test("cancelOnDisconnect maps to cancel_on_disconnect only when opted in", async () => {
  for (const [opts, expected] of [
    [{}, undefined],
    [{ cancelOnDisconnect: false }, undefined],
    [{ cancelOnDisconnect: true }, true],
  ]) {
    let body;
    const adapter = new CommandsAdapter({}, {
      baseUrl: "http://localhost",
      fetch: async (_url, init) => {
        body = JSON.parse(init.body);
        return new Response('data: {"type":"execution_complete"}\n\n', {
          headers: { "content-type": "text/event-stream" },
        });
      },
    });
    await adapter.run("echo hi", opts);
    assert.equal(body.cancel_on_disconnect, expected);
    assert.equal(Object.hasOwn(body, "cancel_on_disconnect"), expected !== undefined);
  }
});

test("native argv rejects invalid inputs before transport", async () => {
  const sparse = ["tool"];
  sparse.length = 2;
  let requests = 0;
  const adapter = new CommandsAdapter({}, {
    baseUrl: "http://localhost",
    fetch: async () => { requests++; throw new Error("unexpected request"); },
  });
  for (const input of [null, 123, {0: "tool", length: 1}, sparse, [], [""], ["tool", null], ["tool", "\0"]]) {
    await assert.rejects(adapter.run(input), /argv requires/);
    await assert.rejects(async () => {
      for await (const _ of adapter.runStream(input)) { /* consume */ }
    }, /argv requires/);
  }
  assert.equal(requests, 0);
});

for (const failure of [false, true]) {
  for (const lateOutput of [false, true]) {
    test(`foreground drains and releases stream: failure=${failure}, lateOutput=${lateOutput}`, async () => {
      const terminal = failure
        ? {type: "error", error: {ename: "CommandExecError", evalue: "7", traceback: []}}
        : {type: "execution_complete", execution_time: 1};
      const output = [{type: "stdout", text: "tail"}, {type: "stderr", text: "error-tail"}];
      const events = lateOutput ? [terminal, ...output] : [...output, terminal];
      const chunks = events.flatMap((event) => {
        const frame = new TextEncoder().encode(`data: ${JSON.stringify({...event, timestamp: 1})}\n\n`);
        return [frame.slice(0, 7), frame.slice(7)];
      });
      let exhausted = false;
      const stream = new ReadableStream({
        pull(controller) {
          if (chunks.length) controller.enqueue(chunks.shift());
          else { exhausted = true; controller.close(); }
        },
      });
      const execution = await createAdapter(stream).run("echo test");
      assert.deepEqual(execution.logs.stdout.map((item) => item.text), ["tail"]);
      assert.deepEqual(execution.logs.stderr.map((item) => item.text), ["error-tail"]);
      assert.equal(execution.exitCode, failure ? 7 : 0);
      assert.equal(exhausted, true);
      assert.equal(stream.locked, false);
    });
  }
}

for (const faultCase of [
  {
    name: "empty_200_eof",
    chunks: [],
    failMidStream: false,
    expectedStdout: [],
    outcome: "incomplete",
  },
  {
    name: "eof_after_init",
    chunks: ['data: {"type":"init","text":"sess-init","timestamp":1}\n\n'],
    failMidStream: false,
    expectedStdout: [],
    outcome: "incomplete",
  },
  {
    name: "eof_after_partial_stdout",
    chunks: [
      'data: {"type":"init","text":"sess-part","timestamp":1}\n\n',
      'data: {"type":"stdout","text":"part-1","timestamp":2}\n\n',
      'data: {"type":"stdout","text":"part-2","timestamp":3}\n\n',
    ],
    failMidStream: false,
    expectedStdout: ["part-1", "part-2"],
    outcome: "incomplete",
  },
  {
    name: "complete_after_stdout",
    chunks: [
      'data: {"type":"init","text":"sess-ok","timestamp":1}\n\n',
      'data: {"type":"stdout","text":"done","timestamp":2}\n\n',
      'data: {"type":"execution_complete","timestamp":3,"execution_time":4}\n\n',
    ],
    failMidStream: false,
    expectedStdout: ["done"],
    outcome: "complete",
  },
  {
    name: "execution_error_terminal",
    chunks: [
      'data: {"type":"init","text":"sess-err","timestamp":1}\n\n',
      'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"9","traceback":["exit status 9"],"exit_code":9},"timestamp":2}\n\n',
    ],
    failMidStream: false,
    expectedStdout: [],
    outcome: "exec_error",
  },
  {
    name: "transport_read_error_mid_stream",
    chunks: [
      'data: {"type":"init","text":"sess-drop","timestamp":1}\n\n',
      'data: {"type":"stdout","text":"partial","timestamp":2}\n\n',
    ],
    failMidStream: true,
    expectedStdout: ["partial"],
    outcome: "transport_error",
  },
]) {
  test(`CommandsAdapter.runInSession SSE fault matrix: ${faultCase.name}`, async () => {
    let requestCount = 0;
    const seenStdout = [];
    const seenInit = [];
    const encoder = new TextEncoder();
    const encoded = faultCase.chunks.map((c) => encoder.encode(c));

    const fetchImpl = async () => {
      requestCount += 1;
      let idx = 0;
      const body = new ReadableStream({
        pull(controller) {
          if (idx < encoded.length) {
            controller.enqueue(encoded[idx]);
            idx += 1;
            return;
          }
          if (faultCase.failMidStream) {
            controller.error(new TypeError("terminated: socket hang up mid-stream"));
            return;
          }
          controller.close();
        },
      });
      return new Response(body, {
        status: 200,
        headers: { "content-type": "text/event-stream" },
      });
    };

    const adapter = new CommandsAdapter(
      {},
      { baseUrl: "http://127.0.0.1:8080", fetch: fetchImpl },
    );
    const handlers = {
      onInit: (ev) => {
        seenInit.push(ev.id);
      },
      onStdout: (msg) => {
        seenStdout.push(msg.text);
      },
    };

    if (faultCase.outcome === "incomplete") {
      await assert.rejects(
        () => adapter.runInSession("sess-matrix", "export X=1", undefined, handlers),
        (err) => {
          assert.ok(err instanceof SandboxException);
          assert.equal(err.error.code, "COMMAND_STREAM_INCOMPLETE");
          assert.equal(err.executionId, undefined);
          assert.match(err.message, /session_id=sess-matrix/);
          assert.doesNotMatch(err.message, /execution_id=/);
          return true;
        },
      );
    } else if (faultCase.outcome === "transport_error") {
      await assert.rejects(
        () => adapter.runInSession("sess-matrix", "export X=1", undefined, handlers),
        (err) => {
          assert.ok(!(err instanceof SandboxException) || err.error.code !== "COMMAND_STREAM_INCOMPLETE");
          assert.match(String(err), /mid-stream/);
          return true;
        },
      );
    } else if (faultCase.outcome === "complete") {
      const execution = await adapter.runInSession("sess-matrix", "export X=1", undefined, handlers);
      assert.equal(execution.id, "sess-ok");
      assert.equal(execution.complete?.executionTimeMs, 4);
      assert.equal(execution.error, undefined);
      assert.equal(execution.exitCode, 0);
      assert.deepEqual(execution.logs.stdout.map((m) => m.text), faultCase.expectedStdout);
    } else if (faultCase.outcome === "exec_error") {
      const execution = await adapter.runInSession("sess-matrix", "export X=1", undefined, handlers);
      assert.equal(execution.id, "sess-err");
      assert.equal(execution.complete, undefined);
      assert.equal(execution.error?.exitCode, 9);
      assert.equal(execution.exitCode, 9);
    }

    assert.deepEqual(seenStdout, faultCase.expectedStdout);
    if (faultCase.name !== "empty_200_eof") {
      assert.equal(seenInit.length, 1);
    }
    assert.equal(requestCount, 1);
  });
}
