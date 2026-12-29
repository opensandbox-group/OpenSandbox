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
"""Exercise snapshot-backed forks against the Docker runtime."""

import asyncio
from contextlib import ExitStack
from datetime import timedelta

import pytest
from opensandbox import Sandbox, SandboxManager, SandboxSync
from opensandbox.exceptions import SandboxApiException

from tests.base_e2e_test import (
    create_connection_config,
    create_connection_config_sync,
    get_e2e_sandbox_resource,
    get_sandbox_image,
    is_kubernetes_runtime,
)

pytestmark = pytest.mark.skipif(
    is_kubernetes_runtime(), reason="The Kubernetes E2E cluster has no snapshot backend"
)
_PATH = "/tmp/fork-workspace.txt"


@pytest.mark.asyncio
async def test_fork_isolates_parallel_writes_and_cleans_up():
    config = create_connection_config()
    resource = get_e2e_sandbox_resource()
    source = await Sandbox.create(
        get_sandbox_image(), connection_config=config, resource=resource
    )
    try:
        await source.files.write_file(_PATH, "base")
        forks = await source.fork(
            count=3,
            max_concurrency=2,
            resource=resource,
            ready_timeout=timedelta(seconds=60),
        )
        try:
            branches = []
            for branch in forks:
                assert isinstance(branch, Sandbox), str(branch)
                assert (await branch.get_info()).snapshot_id == forks.snapshot_id
                assert await branch.files.read_file(_PATH) == "base"
                branches.append(branch)
            assert len(branches) == 3
            assert len({branch.id for branch in branches} | {source.id}) == 4

            runs = await asyncio.gather(
                *(
                    branch.commands.run(f"printf 'candidate-{i}' > {_PATH}")
                    for i, branch in enumerate(branches)
                )
            )
            for i, (branch, run) in enumerate(zip(branches, runs, strict=True)):
                assert run.error is None, run.error
                assert await branch.files.read_file(_PATH) == f"candidate-{i}"
            assert await source.files.read_file(_PATH) == "base"
            await branches[0].destroy()
            assert await branches[1].files.read_file(_PATH) == "candidate-1"
        finally:
            await forks.destroy()
        async with await SandboxManager.create(connection_config=config) as manager:
            with pytest.raises(SandboxApiException) as exc:
                await manager.get_snapshot(forks.snapshot_id)
            assert exc.value.status_code == 404
        assert await source.files.read_file(_PATH) == "base"
    finally:
        await source.destroy()


def test_sync_fork_outlives_source():
    config = create_connection_config_sync()
    resource = get_e2e_sandbox_resource()
    with ExitStack() as cleanup:
        if config.transport is not None:
            cleanup.callback(config.transport.close)
        source = SandboxSync.create(
            get_sandbox_image(), connection_config=config, resource=resource
        )
        try:
            source.files.write_file(_PATH, "base")
            forks = source.fork(count=2, resource=resource)
            cleanup.callback(forks.destroy)
        finally:
            source.destroy()

        assert len(forks.results) == 2
        for branch in forks:
            assert isinstance(branch, SandboxSync), str(branch)
            assert branch.files.read_file(_PATH) == "base"
