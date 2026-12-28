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

from app.history.sanitize import merge_create_request_for_upsert, sanitize_create_request_for_history


def test_sanitize_strips_image_password_and_env_secrets() -> None:
    body = {
        "image": {"uri": "registry.example/sbx", "auth": {"username": "u", "password": "secret"}},
        "env": {"OPENAI_API_KEY": "sk-x", "FOO": "bar"},
        "resourceLimits": {"cpu": "1", "memory": "512Mi"},
        "metadata": {"team": "ml"},
    }
    sanitized = sanitize_create_request_for_history(body)
    assert sanitized is not None
    assert sanitized["requested_image"]["auth"]["password"] == "[REDACTED]"
    assert sanitized["env"]["OPENAI_API_KEY"] == "[REDACTED]"
    assert sanitized["env"]["FOO"] == "bar"
    assert sanitized["metadata"] == {"team": "ml"}


def test_merge_keeps_server_provenance() -> None:
    server = {"provisioning_kind": "image", "requested_image": "a", "resolved_image_uri": "b"}
    console = sanitize_create_request_for_history(
        {"metadata": {"x": "1"}, "resourceLimits": {"cpu": "2", "memory": "1Gi"}}
    )
    merged = merge_create_request_for_upsert(server, console)
    assert merged is not None
    assert merged["provisioning_kind"] == "image"
    assert merged["resolved_image_uri"] == "b"
    assert merged["metadata"] == {"x": "1"}