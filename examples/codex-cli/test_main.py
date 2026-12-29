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
import importlib.util
import os
import shlex
import sys
import types
import unittest
from pathlib import Path
from unittest.mock import patch


class MainModelTest(unittest.TestCase):
    def test_main_passes_model_to_all_codex_commands(self) -> None:
        commands = []

        class FakeSandbox:
            @classmethod
            async def create(cls, *args, **kwargs):
                sandbox = cls()
                sandbox.commands = types.SimpleNamespace(run=sandbox.run)
                return sandbox

            async def __aenter__(self):
                return self

            async def __aexit__(self, *args):
                return None

            async def kill(self):
                return None

            async def run(self, command):
                args = shlex.split(command)
                commands.append(args)
                stdout = []
                if args[:3] == ["codex", "exec", "--json"]:
                    stdout.append(
                        types.SimpleNamespace(
                            text='{"type":"thread.started","thread_id":"test-thread"}'
                        )
                    )
                logs = types.SimpleNamespace(stdout=stdout, stderr=[])
                return types.SimpleNamespace(logs=logs, error=None)

        opensandbox = types.ModuleType("opensandbox")
        opensandbox.Sandbox = FakeSandbox
        config = types.ModuleType("opensandbox.config")
        config.ConnectionConfig = lambda **kwargs: kwargs
        with patch.dict(
            sys.modules, {"opensandbox": opensandbox, "opensandbox.config": config}
        ):
            spec = importlib.util.spec_from_file_location(
                "codex_cli_example", Path(__file__).with_name("main.py")
            )
            module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)

            for model, expected in (
                (None, "gpt-6-luna"),
                ("custom-model", "custom-model"),
            ):
                with self.subTest(model=model), patch.dict(
                    os.environ, {"OPENAI_API_KEY": "test-key"}, clear=True
                ):
                    if model is not None:
                        os.environ["OPENAI_MODEL"] = model
                    commands.clear()
                    asyncio.run(module.main())

                    codex_commands = [
                        args for args in commands if args[:2] == ["codex", "exec"]
                    ]
                    self.assertEqual(len(codex_commands), 3)
                    self.assertEqual(codex_commands[-1][2:4], ["resume", "test-thread"])
                    for args in codex_commands:
                        self.assertIn("-m", args)
                        model_index = args.index("-m")
                        self.assertEqual(args[model_index : model_index + 2], ["-m", expected])


if __name__ == "__main__":
    unittest.main()
