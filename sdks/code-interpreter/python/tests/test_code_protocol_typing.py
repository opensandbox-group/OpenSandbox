#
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
#
"""Type-checked coverage for the ``Codes`` and ``CodesSync`` run() overloads.

This module is listed in ``[tool.pyright].include`` so ``uv run pyright``
verifies that default-context ``run(..., cancel_on_disconnect=True)`` calls
match an overload for both the async and sync protocols.
"""

from __future__ import annotations

import inspect
import typing
from typing import TYPE_CHECKING

from code_interpreter.models.code import CodeContext
from code_interpreter.models.code_sync import CodeContextSync
from code_interpreter.services.code import Codes
from code_interpreter.sync.services.code import CodesSync

if TYPE_CHECKING:
    from opensandbox.models.execd import Execution

    async def _check_async_overloads(codes: Codes, context: CodeContext) -> None:
        default_context: Execution = await codes.run(
            "print(1)", cancel_on_disconnect=True
        )
        with_language: Execution = await codes.run(
            "print(1)", language="python", cancel_on_disconnect=True
        )
        with_context: Execution = await codes.run(
            "print(1)", context=context, cancel_on_disconnect=True
        )
        with_both: Execution = await codes.run(
            "print(1)",
            language="python",
            context=context,
            cancel_on_disconnect=True,
        )
        default_flag: Execution = await codes.run("print(1)")
        _ = (default_context, with_language, with_context, with_both, default_flag)

    def _check_sync_overloads(codes: CodesSync, context: CodeContextSync) -> None:
        default_context: Execution = codes.run("print(1)", cancel_on_disconnect=True)
        with_language: Execution = codes.run(
            "print(1)", language="python", cancel_on_disconnect=True
        )
        with_context: Execution = codes.run(
            "print(1)", context=context, cancel_on_disconnect=True
        )
        with_both: Execution = codes.run(
            "print(1)",
            language="python",
            context=context,
            cancel_on_disconnect=True,
        )
        default_flag: Execution = codes.run("print(1)")
        _ = (default_context, with_language, with_context, with_both, default_flag)


def _overloads(func: object) -> list[typing.Callable[..., object]]:
    get_overloads = getattr(typing, "get_overloads", None)
    if get_overloads is None:  # pragma: no cover - Python 3.10
        return []
    return list(get_overloads(func))


def _assert_all_overloads_accept_cancel_on_disconnect(func: object) -> None:
    overloads = _overloads(func)
    assert overloads, "run() has no registered overloads"
    for overload in overloads:
        parameter = inspect.signature(overload).parameters["cancel_on_disconnect"]
        assert parameter.default is False


def test_codes_run_overloads_accept_cancel_on_disconnect() -> None:
    _assert_all_overloads_accept_cancel_on_disconnect(Codes.run)


def test_codes_sync_run_overloads_accept_cancel_on_disconnect() -> None:
    _assert_all_overloads_accept_cancel_on_disconnect(CodesSync.run)
