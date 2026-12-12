# Copyright 2025 The OpenSandbox Authors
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

from datetime import datetime, timezone
from unittest.mock import MagicMock

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSandboxRequest, NetworkPolicy
from opensandbox_server.config import AppConfig
from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider
from opensandbox_server.services.k8s.create_helpers import _build_create_workload_context


@pytest.mark.parametrize("token", ["", "short", "A" * 64])
def test_invalid_pool_token_rejected_before_dispatch(token):
    client = MagicMock()
    request = CreateSandboxRequest(extensions={"poolRef": "pool", "poolEgressToken": token},
                                   networkPolicy=NetworkPolicy(default_action="deny", egress=[]))
    with pytest.raises(HTTPException) as failure:
        BatchSandboxProvider(client).validate_create_request(request, "test")
    assert failure.value.status_code == 400
    client.create_custom_object.assert_not_called()


def test_claim_token_kept_out_of_workload_environment():
    token = "a" * 64
    request = CreateSandboxRequest(extensions={"poolRef": "pool", "poolEgressToken": token},
                                   networkPolicy=NetworkPolicy(default_action="deny", egress=[]))
    context = _build_create_workload_context(AppConfig(runtime={"type": "kubernetes", "execd_image": "test-execd"}, egress={"image": "test-egress"}), request, "claim", datetime.now(timezone.utc),
                                              lambda: "b" * 64, lambda: "c" * 64)
    assert context.annotations["opensandbox.io/egress-auth-token"] == token
    assert context.egress_settings.auth_token == token
    assert token not in context.sandbox_env.values()
