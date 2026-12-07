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

from ..models.credential_auth_metadata_body_digest import CredentialAuthMetadataBodyDigest
from ..types import UNSET, Unset

T = TypeVar("T", bound="CredentialAuthMetadata")


@_attrs_define
class CredentialAuthMetadata:
    """Sanitized auth shape — `type` (plus `name` for `apiKey`) for static kinds; `credential` and optional `bodyDigest`
    for the typeless exchange form.

        Attributes:
            type_ (str | Unset):
            name (str | Unset):
            credential (str | Unset):
            body_digest (CredentialAuthMetadataBodyDigest | Unset): Configured digest mode for typeless exchange auth.
    """

    type_: str | Unset = UNSET
    name: str | Unset = UNSET
    credential: str | Unset = UNSET
    body_digest: CredentialAuthMetadataBodyDigest | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        type_ = self.type_

        name = self.name

        credential = self.credential

        body_digest: str | Unset = UNSET
        if not isinstance(self.body_digest, Unset):
            body_digest = self.body_digest.value

        field_dict: dict[str, Any] = {}

        field_dict.update({})
        if type_ is not UNSET:
            field_dict["type"] = type_
        if name is not UNSET:
            field_dict["name"] = name
        if credential is not UNSET:
            field_dict["credential"] = credential
        if body_digest is not UNSET:
            field_dict["bodyDigest"] = body_digest

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        type_ = d.pop("type", UNSET)

        name = d.pop("name", UNSET)

        credential = d.pop("credential", UNSET)

        _body_digest = d.pop("bodyDigest", UNSET)
        body_digest: CredentialAuthMetadataBodyDigest | Unset
        if isinstance(_body_digest, Unset):
            body_digest = UNSET
        else:
            body_digest = CredentialAuthMetadataBodyDigest(_body_digest)

        credential_auth_metadata = cls(
            type_=type_,
            name=name,
            credential=credential,
            body_digest=body_digest,
        )

        return credential_auth_metadata
