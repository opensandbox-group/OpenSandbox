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

from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

T = TypeVar("T", bound="CreateSandboxRequestExtensions")


@_attrs_define
class CreateSandboxRequestExtensions:
    """Opaque container for provider-specific or transient parameters not supported by the core API.

    **Note**: This field is reserved for internal features, experimental flags, or temporary behaviors. Standard
    parameters should be proposed as core API fields.

    **Best Practices**:
    - **Namespacing**: Use prefixed keys (e.g., `storage.id`) to prevent collisions.
    - **Pass-through**: SDKs and middleware must treat this object as opaque and pass it through transparently.

    **Well-known keys**:
    - `kubernetes.podNamePrefix`: Optional DNS subdomain of up to 126 characters for dedicated BatchSandbox Pod names.
    The controller appends a stable suffix and replica index. Incompatible with `poolRef`.
    - `kubernetes.podReplacementPolicy`: Dedicated BatchSandbox Pods only; incompatible with `poolRef`.
      `Recreate` (default) replaces missing Pods. `Never` fails the sandbox with `PodLost`
      instead once the controller has recorded a Pod as started. Unobserved starts,
      provisioning retries, and intentional pause/resume are not protected.
      Upgrade the CRDs first, then the controller, then the server and opt-in callers.
    - `access.renew.extend.seconds` (**deprecated**): Decimal integer
      string from **300** to **86400** (5 minutes to 24 hours
      inclusive). Opts the sandbox into OSEP-0009 renew-on-access and
      sets per-renewal extension seconds. Omit to disable. Invalid
      values are rejected at creation with HTTP 400 (validated on the
      lifecycle create endpoint via `validate_extensions` in server
      `src/extensions/validation.py`). Superseded by
      `lifecycle.renewalPolicy.extendSeconds`: prefer the structured
      field in new code. The extensions key remains supported
      throughout 1.x and is removed in 2.0; when both are set, their
      parsed values must match or creation fails with HTTP 400.

    """

    additional_properties: dict[str, str] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        create_sandbox_request_extensions = cls()

        create_sandbox_request_extensions.additional_properties = d
        return create_sandbox_request_extensions

    @property
    def additional_keys(self) -> list[str]:
        return list(self.additional_properties.keys())

    def __getitem__(self, key: str) -> str:
        return self.additional_properties[key]

    def __setitem__(self, key: str, value: str) -> None:
        self.additional_properties[key] = value

    def __delitem__(self, key: str) -> None:
        del self.additional_properties[key]

    def __contains__(self, key: str) -> bool:
        return key in self.additional_properties
