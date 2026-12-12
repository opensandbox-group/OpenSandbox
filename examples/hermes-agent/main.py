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

import asyncio
import os
import shlex
from datetime import timedelta

from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig

# Install a Hermes Agent release from its lockfile (uv and git are already in
# the code-interpreter image; uv fetches Python 3.14).
INSTALL_HERMES = (
    "git -c advice.detachedHead=false clone -q --depth 1 --branch v0.23.6 "
    "https://github.com/NousResearch/hermes-agent /opt/hermes-agent "
    "&& uv sync -q --frozen --no-dev --python 3.14 --project /opt/hermes-agent "
    "&& ln -s /opt/hermes-agent/.venv/bin/hermes /usr/local/bin/hermes "
    "&& hermes --version"
)


async def _print_execution_logs(execution) -> None:
    for msg in execution.logs.stdout:
        print(f"[stdout] {msg.text}")
    for msg in execution.logs.stderr:
        print(f"[stderr] {msg.text}")
    if execution.error:
        print(f"[error] {execution.error.name}: {execution.error.value}")


async def main() -> None:
    domain = os.getenv("SANDBOX_DOMAIN", "localhost:8080")
    api_key = os.getenv("SANDBOX_API_KEY")
    openai_api_key = os.environ["OPENAI_API_KEY"]
    openai_model = os.getenv("OPENAI_MODEL", "gpt-4o-mini")
    image = os.getenv(
        "SANDBOX_IMAGE",
        "sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0",
    )

    config = ConnectionConfig(
        domain=domain,
        api_key=api_key,
        request_timeout=timedelta(seconds=60),
    )

    sandbox = await Sandbox.create(
        image,
        connection_config=config,
        env={"OPENAI_API_KEY": openai_api_key},
    )

    # hermes ignores the HERMES_INFERENCE_MODEL variable, so the model is a flag.
    model = f"-m {shlex.quote(openai_model)}"

    try:
        install_exec = await sandbox.commands.run(INSTALL_HERMES)
        await _print_execution_logs(install_exec)

        # Multi-turn: -c continues the most recent session. Hermes also keeps
        # long-term memory across sessions, so the follow-up asks about
        # something only this session knows: the number it just picked.
        first_turn = await sandbox.commands.run(
            "hermes chat -Q "
            '-q "Pick a random number between 1 and 1000. Reply with just the number." '
            f"{model}"
        )
        await _print_execution_logs(first_turn)

        resume_exec = await sandbox.commands.run(
            "hermes chat -Q -c "
            '-q "Add 1 to the number you picked. Reply with just the result." '
            f"{model}"
        )
        await _print_execution_logs(resume_exec)
    finally:
        await sandbox.destroy()


if __name__ == "__main__":
    asyncio.run(main())
