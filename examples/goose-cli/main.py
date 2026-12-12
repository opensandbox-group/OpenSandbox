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
from datetime import timedelta

from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig

# Install the goose CLI from its official release binary.
INSTALL_GOOSE = (
    "curl -fsSL https://github.com/aaif-goose/goose/releases/download/stable/"
    'goose-"$(uname -m)"-unknown-linux-gnu.tar.gz | tar -xz -C /usr/local/bin '
    "&& goose --version"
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
    openai_host = os.getenv("OPENAI_HOST")
    goose_model = os.getenv("GOOSE_MODEL", "gpt-4o-mini")
    image = os.getenv(
        "SANDBOX_IMAGE",
        "sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0",
    )

    config = ConnectionConfig(
        domain=domain,
        api_key=api_key,
        request_timeout=timedelta(seconds=60),
    )

    # Without GOOSE_PROVIDER, `goose run` exits with "No provider configured".
    env = {
        "GOOSE_PROVIDER": "openai",
        "GOOSE_MODEL": goose_model,
        "OPENAI_API_KEY": openai_api_key,
        "OPENAI_HOST": openai_host,
    }
    env = {k: v for k, v in env.items() if v is not None}

    sandbox = await Sandbox.create(
        image,
        connection_config=config,
        env=env,
    )

    try:
        install_exec = await sandbox.commands.run(INSTALL_GOOSE)
        await _print_execution_logs(install_exec)

        # Multi-turn: name the session, then resume it by name with -r so the
        # follow-up turn keeps the context of the first, and the reply is "42".
        first_turn = await sandbox.commands.run(
            "goose run -n opensandbox-demo "
            '-t "Remember this for later: my favorite sandbox number is 42."'
        )
        await _print_execution_logs(first_turn)

        resume_exec = await sandbox.commands.run(
            "goose run -n opensandbox-demo -r "
            '-t "What is my favorite sandbox number? Reply with just the number."'
        )
        await _print_execution_logs(resume_exec)
    finally:
        await sandbox.destroy()


if __name__ == "__main__":
    asyncio.run(main())
