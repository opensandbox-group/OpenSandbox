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

import httpx

from opensandbox.api.lifecycle.api.volumes import (
    create_workspace_volume,
    get_workspace_volume,
    list_workspace_volumes,
    release_workspace_volume,
)
from opensandbox.api.lifecycle.client import Client
from opensandbox.api.lifecycle.models import (
    CreateWorkspaceVolumeRequest,
    RequestValidationErrorResponse,
)


def test_volume_clients_parse_validation_errors() -> None:
    detail = {
        "loc": ["body", "accessModes", 0],
        "msg": "Invalid access mode",
        "type": "enum",
    }
    transport = httpx.MockTransport(
        lambda _: httpx.Response(422, json={"detail": [detail]})
    )
    with Client(
        base_url="http://test",
        httpx_args={"transport": transport},
        raise_on_unexpected_status=True,
    ) as client:
        results = (
            create_workspace_volume.sync_detailed(
                client=client, body=CreateWorkspaceVolumeRequest("work")
            ),
            list_workspace_volumes.sync_detailed(client=client),
            get_workspace_volume.sync_detailed("work", client=client),
            release_workspace_volume.sync_detailed("work", client=client),
        )
    for result in results:
        assert result.status_code == 422
        assert isinstance(result.parsed, RequestValidationErrorResponse)
        assert result.parsed.to_dict() == {"detail": [detail]}
