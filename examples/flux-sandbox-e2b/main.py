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

# Copyright 2026 Alibaba Group Holding Ltd.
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

"""E2B (envd) sandbox example: create a sandbox, run a command, move files.

Run without arguments for the full demo:

    python main.py

Or drive the same operations as a small CLI:

    python main.py create                               # create a sandbox, print its id
    python main.py exec <sandbox_id> "uname -sr"         # run a command
    python main.py upload <sandbox_id> ./local.txt /home/user/remote.txt
    python main.py download <sandbox_id> /home/user/remote.txt ./back.txt
    python main.py health <sandbox_id>                   # check envd reachability
    python main.py rm <sandbox_id>                       # destroy the sandbox

`create`, `rm`, and any command given a sandbox_id resolve the endpoint through the
OpenSandbox API, so they need the SDK installed and SANDBOX_DOMAIN / SANDBOX_API_KEY
set. Pass --endpoint to skip resolution entirely: then no SDK and no API key are
needed, which is how you attach to a sandbox someone else created.

Commands that resolve by sandbox_id also wait for the sandbox to become ready
(see wait_for_envd), because `create` deliberately skips the SDK's health check --
otherwise a create immediately followed by exec would fail intermittently. Use
--wait-timeout to bound that wait, or 0 to probe once without waiting.

Environment variables:

    SANDBOX_DOMAIN       OpenSandbox server address (default 127.0.0.1:8080)
    SANDBOX_API_KEY      API key; needed by the SDK calls, not by --endpoint mode
    SANDBOX_IMAGE        sandbox image (default ubuntu-22-04-custom)
    E2B_SANDBOX_GROUP    sandbox group; E2B mode requires it (default sg-e2b)
    ENVD_VIA             "proxy" (default) or "direct"
    ENVD_ACCESS_TOKEN    envd's X-Access-Token, if envd is configured with one

See envd_client.py for why the data plane talks to envd directly instead of
going through the SDK's commands/files APIs.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import tempfile
from typing import Optional

from envd_client import (
    EnvdClient,
    FluxSandboxError,
    create_sandbox,
    kill_sandbox,
    wait_for_envd,
)


def _via() -> str:
    return os.getenv("ENVD_VIA", "proxy")


def _client_for(args) -> EnvdClient:
    """Build an envd client, waiting for a freshly created sandbox to come up.

    With an explicit --endpoint the sandbox is assumed to be running already, so
    nothing is waited for. Resolving by sandbox_id does wait: see wait_for_envd for
    why a create immediately followed by a data-plane call would otherwise fail.
    """
    access_token = os.getenv("ENVD_ACCESS_TOKEN") or None
    if args.endpoint:
        return EnvdClient(args.endpoint, access_token=access_token)

    if args.wait_timeout > 0:
        print(f"waiting for sandbox {args.sandbox_id} to become ready ...", file=sys.stderr)
    return wait_for_envd(
        args.sandbox_id,
        use_server_proxy=_via() == "proxy",
        timeout_seconds=args.wait_timeout,
        access_token=access_token,
    )


# ============================================================================
# Demo
# ============================================================================

def demo() -> int:
    image = os.getenv("SANDBOX_IMAGE", "ubuntu-22-04-custom")
    group = os.getenv("E2B_SANDBOX_GROUP", "sg-e2b")
    use_server_proxy = _via() == "proxy"
    access_token = os.getenv("ENVD_ACCESS_TOKEN") or None

    print(f"creating E2B sandbox (image={image}, group={group}, via={_via()}) ...")
    sandbox_id = create_sandbox(image=image, group=group, use_server_proxy=use_server_proxy)
    print(f"sandbox id: {sandbox_id}")

    try:
        # create_sandbox skips the SDK health check, so wait for envd ourselves.
        print("waiting for envd ...")
        envd = wait_for_envd(sandbox_id, use_server_proxy=use_server_proxy,
                             access_token=access_token)
        print(f"envd endpoint: {envd.base_url}")

        # --- run a command, streaming stdout/stderr as it arrives ---
        print("\n=== exec ===")
        result = envd.run(
            "echo \"hello from $(uname -sr)\"; echo 'this goes to stderr' >&2",
            envs={"DEMO": "1"},
            cwd="/tmp",
            on_stdout=lambda chunk: sys.stdout.write(chunk.decode("utf-8", "replace")),
            on_stderr=lambda chunk: sys.stderr.write(chunk.decode("utf-8", "replace")),
        )
        print(f"exit code: {result.exit_code}")
        if result.exit_code != 0:
            return 1

        # --- upload, then read it back from inside the sandbox ---
        # A relative path is resolved against the template's default user home, so
        # this works whether that user is `user`, `root`, or something else.
        print("\n=== upload ===")
        payload = "round-trip payload\n"
        with tempfile.NamedTemporaryFile("w", suffix=".txt", delete=False) as fh:
            fh.write(payload)
            local_path = fh.name
        remote_path = "opensandbox-demo.txt"
        print(f"upload response: {json.dumps(envd.upload(local_path, remote_path), ensure_ascii=False)}")

        check = envd.run(f"cat {remote_path}")
        read_back = check.stdout.decode("utf-8", "replace")
        if read_back != payload:
            print(f"round-trip mismatch: sent {payload!r}, read back {read_back!r}", file=sys.stderr)
            return 1
        print(f"read back in sandbox: {read_back.strip()!r}")

        # --- write a file inside the sandbox, then download it ---
        print("\n=== download ===")
        written = "written inside the sandbox"
        envd.run(f"echo '{written}' > {remote_path}")
        with tempfile.NamedTemporaryFile("r", suffix=".txt", delete=False) as fh:
            out_path = fh.name
        size = envd.download(remote_path, out_path)
        with open(out_path) as fh:
            downloaded = fh.read().strip()
        if downloaded != written:
            print(f"download mismatch: expected {written!r}, got {downloaded!r}", file=sys.stderr)
            return 1
        print(f"downloaded {size} bytes: {downloaded!r}")

        os.unlink(local_path)
        os.unlink(out_path)
        print("\ndone")
        return 0
    finally:
        print(f"\ndestroying sandbox {sandbox_id} ...")
        try:
            kill_sandbox(sandbox_id, use_server_proxy=use_server_proxy)
            print("destroyed")
        except Exception as exc:  # cleanup should not mask the real result
            print(f"cleanup failed: {exc}", file=sys.stderr)


# ============================================================================
# CLI
# ============================================================================

def _parse_env(pairs) -> Optional[dict]:
    envs = {}
    for item in pairs or []:
        if "=" not in item:
            raise SystemExit(f"--env expects K=V, got: {item}")
        key, value = item.split("=", 1)
        envs[key] = value
    return envs or None


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="E2B (envd) sandbox example and CLI. Run with no arguments for the demo.",
    )
    parser.add_argument(
        "--endpoint", default=None,
        help="envd address, e.g. 10.233.69.159:49983 or <server>/sandboxes/<id>/proxy/49983. "
             "Skips endpoint resolution, the readiness wait, and the opensandbox SDK.",
    )
    parser.add_argument(
        "--wait-timeout", type=float, default=60.0, metavar="SECONDS",
        help="how long to wait for a sandbox to become ready when resolving by "
             "sandbox_id (default 60; 0 probes once without waiting)",
    )
    sub = parser.add_subparsers(dest="action")

    p_create = sub.add_parser("create", help="create an E2B sandbox")
    p_create.add_argument("--image", default=os.getenv("SANDBOX_IMAGE", "ubuntu-22-04-custom"))
    p_create.add_argument("--group", default=os.getenv("E2B_SANDBOX_GROUP", "sg-e2b"))
    p_create.add_argument("--ttl-minutes", type=int, default=30)

    p_exec = sub.add_parser("exec", help="run a command in the sandbox")
    p_exec.add_argument("sandbox_id")
    p_exec.add_argument("command")
    p_exec.add_argument("--cwd", default=None)
    p_exec.add_argument("--env", action="append", default=[], metavar="K=V")

    p_up = sub.add_parser("upload", help="upload a file into the sandbox")
    p_up.add_argument("sandbox_id")
    p_up.add_argument("local_path")
    p_up.add_argument("remote_path")

    p_down = sub.add_parser("download", help="download a file from the sandbox")
    p_down.add_argument("sandbox_id")
    p_down.add_argument("remote_path")
    p_down.add_argument("local_path")

    p_rm = sub.add_parser("rm", help="destroy the sandbox")
    p_rm.add_argument("sandbox_id")

    p_health = sub.add_parser("health", help="check envd reachability (GET /health)")
    p_health.add_argument("sandbox_id", nargs="?", default=None)

    return parser


def main(argv=None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if args.action is None:
        return demo()

    try:
        if args.action == "create":
            print(create_sandbox(
                image=args.image,
                group=args.group,
                timeout_minutes=args.ttl_minutes,
                use_server_proxy=_via() == "proxy",
            ))
            return 0

        if args.action == "rm":
            kill_sandbox(args.sandbox_id, use_server_proxy=_via() == "proxy")
            print(f"destroyed sandbox {args.sandbox_id}")
            return 0

        if not args.endpoint and not args.sandbox_id:
            raise SystemExit(
                "need a sandbox_id, or --endpoint to address envd directly "
                "(e.g. --endpoint 10.233.69.159:49983)"
            )

        client = _client_for(args)

        if args.action == "health":
            print("envd ok (204)" if client.health() else "unexpected envd response")
            return 0

        if args.action == "exec":
            result = client.run(
                args.command,
                envs=_parse_env(args.env),
                cwd=args.cwd,
                on_stdout=lambda chunk: sys.stdout.write(chunk.decode("utf-8", "replace")),
                on_stderr=lambda chunk: sys.stderr.write(chunk.decode("utf-8", "replace")),
            )
            if result.exit_code is None:
                print("warning: no EndEvent received, exit code unknown", file=sys.stderr)
                return 1
            return result.exit_code

        if args.action == "upload":
            print(json.dumps(client.upload(args.local_path, args.remote_path), ensure_ascii=False))
            return 0

        if args.action == "download":
            size = client.download(args.remote_path, args.local_path)
            print(f"downloaded {size} bytes -> {args.local_path}")
            return 0

    except FluxSandboxError as exc:
        # Covers both envd failures and control-plane failures (bad sandbox group,
        # bad template name, unreachable server, missing SDK) with one clean line.
        print(f"error: {exc}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130

    print(f"unknown action: {args.action}", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
