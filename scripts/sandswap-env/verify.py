# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""End-to-end check of the sandswap runtime through the OpenSandbox Python SDK.

Drives the public SDK only (no Sandswap API calls): create, foreground and
background commands, files, the explicit pause refusal, and kill. Every step
prints its wall time so the run doubles as a latency sample.

Environment:
    OPENSANDBOX_API_KEY      server API key (required)
    OPENSANDBOX_DOMAIN       lifecycle server host[:port] (default 127.0.0.1:8080)
    OPENSANDBOX_PROTOCOL     http | https (default http)
    SANDSWAP_IMAGE           image mapped to a Sandswap template (default python:3.12)
    SANDSWAP_CPU             resourceLimits.cpu fitting the Sandswap pool spec (default 2)
    SANDSWAP_MEMORY          resourceLimits.memory fitting the Sandswap pool spec (default 256Mi)

The CPU/memory defaults matter: Sandswap schedules a sandbox onto a pooled VM
whose spec must satisfy resourceLimits, otherwise every command answers 503
NO_AVAILABLE_SANDBOX. Match them to the `specs:`/`pool:` of your sandlot.
"""

from __future__ import annotations

import os
import sys
import time
from datetime import timedelta

import httpx

from opensandbox.config import ConnectionConfigSync
from opensandbox.exceptions.sandbox import SandboxException
from opensandbox.models.sandboxes import SandboxFilter
from opensandbox.sync import SandboxManagerSync, SandboxSync as Sandbox
from opensandbox.models.execd import RunCommandOpts
from opensandbox.models.filesystem import DirectoryListEntry, MoveEntry, SetPermissionEntry, WriteEntry

API_KEY = os.environ.get("OPENSANDBOX_API_KEY", "")
DOMAIN = os.environ.get("OPENSANDBOX_DOMAIN", "127.0.0.1:8080")
PROTOCOL = os.environ.get("OPENSANDBOX_PROTOCOL", "http")
IMAGE = os.environ.get("SANDSWAP_IMAGE", "python:3.12")
CPU = os.environ.get("SANDSWAP_CPU", "2")
MEMORY = os.environ.get("SANDSWAP_MEMORY", "256Mi")

STEP = 0


def stderr_text(execution) -> str:
    return "".join(message.text for message in execution.logs.stderr)


def breakdown(sandbox, command_id: str, sdk_ms: float) -> None:
    """Print where a command's time went, layer by layer.

    The adapter reports Sandswap's own breakdown (warden exec, sandlot, gateway)
    plus what it observed; sdk_ms is what this process measured for the whole
    SDK call, so the difference to the adapter's total is the SDK + HTTP share.
    """
    endpoint = sandbox.get_endpoint(44772)
    url = f"http://{endpoint.endpoint}/command/status/{command_id}"
    headers = dict(endpoint.headers or {})
    resp = httpx.Client(trust_env=False).get(url, headers=headers, timeout=10)
    timing = dict(
        part.split("=", 1) for part in resp.headers.get("X-Sandswap-Timing", "").split(" ") if "=" in part
    )
    if not timing:
        print("    (adapter reported no timing header)")
        return
    exec_ms = float(timing.get("exec_ms", 0))
    sandlot_ms = float(timing.get("sandlot_ms", 0))
    gateway_ms = float(timing.get("gateway_ms", 0))
    layers = [
        ("in-guest exec (warden)", exec_ms),
        ("sandlot layer", sandlot_ms - exec_ms),
        ("gateway layer", gateway_ms - sandlot_ms),
        ("adapter overhead", float(timing.get("adapter_ms", 0))),
    ]
    print(f"    where the time went  [strategy={timing.get('strategy')} lease={timing.get('lease')}"
          + (f" polls={timing['polls']}" if "polls" in timing else "") + "]")
    scope = "the start call only" if timing.get("strategy") == "redirect" else "the whole command"
    print(f"        {'Sandswap exec call':28} {gateway_ms:7.1f} ms  (Sandswap-reported, {scope})")
    for name, ms in layers:
        print(f"            {name:24} {ms:7.1f} ms")
    total_ms = float(timing.get("total_ms", 0))
    print(f"        {'adapter total (to terminal event)':28} {total_ms:7.1f} ms")
    if sdk_ms == sdk_ms:  # not NaN: a single SDK call was timed
        print(f"        {'SDK + HTTP (client side)':28} {sdk_ms - total_ms:7.1f} ms")
        print(f"        {'total (SDK call)':28} {sdk_ms:7.1f} ms")


def step(title: str) -> None:
    global STEP
    STEP += 1
    print(f"\n[{STEP}] {title}")


result_ms: list[float] = []


def timed(label: str, fn, *, render=None):
    start = time.perf_counter()
    result = fn()
    elapsed = (time.perf_counter() - start) * 1000
    result_ms[:] = [elapsed]
    shown = render(result) if render else result
    print(f"    {label}: {shown}  ({elapsed:.1f} ms)")
    return result


def main() -> int:
    if not API_KEY:
        print("OPENSANDBOX_API_KEY is required", file=sys.stderr)
        return 2
    config = ConnectionConfigSync(api_key=API_KEY, domain=DOMAIN, protocol=PROTOCOL)
    manager = SandboxManagerSync.create(config)

    step(f"Sandbox.create(image={IMAGE!r}, cpu={CPU}, memory={MEMORY})")
    sandbox = timed(
        "create -> ready",
        lambda: Sandbox.create(
            IMAGE,
            entrypoint=["sleep", "infinity"],
            timeout=timedelta(minutes=10),
            env={"GREETING": "from sandswap"},
            metadata={"demo": "sandswap"},
            resource={"cpu": CPU, "memory": MEMORY},
            connection_config=config,
        ),
        render=lambda sb: f"id={sb.id}",
    )
    try:
        info = sandbox.get_info()
        print(f"    state={info.status.state} expires_at={info.expires_at} metadata={info.metadata}")

        step("foreground command (env from create, cwd, stderr)")
        result = timed(
            "commands.run",
            lambda: sandbox.commands.run(
                'echo "hello $GREETING"; echo warn >&2; head -1 /etc/os-release; pwd',
                opts=RunCommandOpts(working_directory="/workspace"),
            ),
            render=lambda r: f"exit_code={r.exit_code} stdout={r.text!r} stderr={stderr_text(r)!r}",
        )
        assert result.exit_code == 0, result
        assert "hello from sandswap" in result.text
        breakdown(sandbox, result.id, result_ms[0])

        step("non-zero exit is reported through exit_code and the error event")
        failed = timed(
            "commands.run('exit 3')",
            lambda: sandbox.commands.run("exit 3"),
            render=lambda r: f"exit_code={r.exit_code} error={r.error.name if r.error else None}: {r.error.value if r.error else None}",
        )
        assert failed.exit_code == 3 and failed.error is not None, failed
        breakdown(sandbox, failed.id, result_ms[0])

        step("files: write, read, list, move, chmod, info")
        sandbox.files.write_file("/workspace/demo/hello.txt", "hi from opensandbox\n")
        sandbox.files.create_directories([WriteEntry(path="/workspace/demo/nested")])
        content = timed("read_file", lambda: sandbox.files.read_file("/workspace/demo/hello.txt"))
        assert content == "hi from opensandbox\n", content
        entries = timed(
            "list_directory(depth=2)",
            lambda: sandbox.files.list_directory(DirectoryListEntry(path="/workspace/demo", depth=2)),
            render=lambda items: [item.path for item in items],
        )
        assert any(item.path.endswith("/nested") for item in entries), entries
        sandbox.files.move_files([MoveEntry(src="/workspace/demo/hello.txt", dest="/workspace/demo/renamed.txt")])
        sandbox.files.set_permissions([SetPermissionEntry(path="/workspace/demo/renamed.txt", mode=600)])
        infos = sandbox.files.get_file_info(["/workspace/demo/renamed.txt"])
        print(f"    get_file_info: size={infos['/workspace/demo/renamed.txt'].size} mode={oct(infos['/workspace/demo/renamed.txt'].mode)}")
        # Sandswap reports its three-layer timing on file ops as well; the
        # SDK does not expose response headers, so read one through the
        # adapter directly with the sandbox's execd token.
        endpoint = sandbox.get_endpoint(44772)
        probe = httpx.Client(trust_env=False).get(
            f"http://{endpoint.endpoint}/files/info",
            params={"path": "/workspace/demo/renamed.txt"},
            headers=dict(endpoint.headers or {}),
            timeout=10,
        )
        print(f"    file op timing (files/info): {probe.headers.get('X-Sandswap-Timing', '(none)')}")

        step("background command: start, poll logs, final status")
        execution = sandbox.commands.run("for i in 1 2 3; do echo tick $i; sleep 0.4; done; echo done", opts=RunCommandOpts(background=True, timeout=timedelta(seconds=60)))
        print(f"    started execution_id={execution.id}")
        time.sleep(0.9)
        page = sandbox.commands.get_background_command_logs(execution.id)
        print(f"    logs while running: {page.content!r} cursor={page.cursor}")
        deadline = time.time() + 20
        while time.time() < deadline:
            status = sandbox.commands.get_command_status(execution.id)
            if not status.running:
                break
            time.sleep(0.3)
        tail = sandbox.commands.get_background_command_logs(execution.id, cursor=page.cursor)
        print(f"    status: running={status.running} exit_code={status.exit_code}; logs after cursor: {tail.content!r}")
        assert status.exit_code == 0, status
        assert "done" in tail.content
        breakdown(sandbox, execution.id, float("nan"))

        step("longer foreground command (sync path; the guest time is the command itself)")
        result = timed(
            "commands.run(1.2s pipeline)",
            lambda: sandbox.commands.run("for i in 1 2 3; do echo step $i; sleep 0.4; done", opts=RunCommandOpts(timeout=timedelta(seconds=30))),
            render=lambda r: f"exit_code={r.exit_code} stdout={r.text!r}",
        )
        assert result.exit_code == 0 and "step 3" in result.text
        breakdown(sandbox, result.id, result_ms[0])

        step("pause is refused explicitly (Sandswap has no pause/resume)")
        try:
            sandbox.pause()
            raise AssertionError("pause must raise on sandswap")
        except SandboxException as exc:
            print(f"    pause raised {type(exc).__name__}: {str(exc).splitlines()[0][:120]}")

        step("list / metadata patch / renew")
        listed = manager.list_sandbox_infos(SandboxFilter()).sandbox_infos
        print(f"    list_sandbox_infos -> {len(listed)} sandbox(es), ours present: {any(sb.id == sandbox.id for sb in listed)}")
        patched = sandbox.patch_metadata({"owner": "demo", "demo": None})
        print(f"    metadata after patch: {patched.metadata}")
        renewed = sandbox.renew(timedelta(minutes=5))
        print(f"    renewed expires_at={renewed.expires_at}")

        step("kill")
        timed("kill", sandbox.kill)
        remaining = [sb.id for sb in manager.list_sandbox_infos(SandboxFilter()).sandbox_infos if sb.id == sandbox.id]
        print(f"    sandbox still listed: {remaining}")
        assert not remaining
    finally:
        try:
            sandbox.kill()
        except Exception:  # noqa: BLE001 - cleanup only; the kill may already have happened
            pass

    print("\nOK: sandswap runtime passed every step through the Python SDK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
