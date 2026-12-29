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

"""Fresh, bounded API access for metadata; deliberately bypasses informers."""

import re
from typing import Any

from kubernetes.client import CustomObjectsApi

GROUP = "sandbox.opensandbox.io"
VERSION = "v1alpha1"
PLURAL = "snapshotrecords"
REQUEST_TIMEOUT = (5, 15)


class KubernetesSnapshotAPI:
    def __init__(self, api: CustomObjectsApi, namespace: str):
        if (
            not namespace
            or len(namespace) > 63
            or not re.fullmatch(
                r"[a-z0-9](?:[-a-z0-9]*[a-z0-9])?",
                namespace,
            )
        ):
            raise ValueError("An explicit valid metadata namespace is required")
        self.namespace = namespace
        self._api = api
        self._args = dict(
            group=GROUP,
            version=VERSION,
            plural=PLURAL,
            namespace=namespace,
            _request_timeout=REQUEST_TIMEOUT,
        )

    def close(self) -> None:
        client = getattr(self._api, "api_client", None)
        close = getattr(client, "close", None)
        if callable(close):
            close()

    def create(self, body: dict[str, Any]) -> dict[str, Any]:
        return self._api.create_namespaced_custom_object(
            **self._args, body=body, field_validation="Strict"
        )

    def get(self, name: str) -> dict[str, Any]:
        result = self._api.get_namespaced_custom_object(**self._args, name=name)
        if not isinstance(result, dict):
            raise ValueError("Invalid metadata get response")
        return result

    def replace(self, name: str, body: dict[str, Any]) -> dict[str, Any]:
        result = self._api.replace_namespaced_custom_object(
            **self._args,
            name=name,
            body=body,
            field_validation="Strict",
        )
        if not isinstance(result, dict):
            raise ValueError("Invalid metadata replace response")
        return result

    def delete(self, name: str, uid: str, revision: str) -> dict[str, Any]:
        return self._api.delete_namespaced_custom_object(
            **self._args,
            name=name,
            body={"preconditions": {"uid": uid, "resourceVersion": revision}},
        )

    def list(self, *, continuation: str, selector: str) -> dict[str, Any]:
        return self._api.list_namespaced_custom_object(
            **self._args,
            limit=200,
            _continue=continuation,
            label_selector=selector,
        )
