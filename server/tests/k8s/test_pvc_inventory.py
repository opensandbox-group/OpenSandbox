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

import pytest

from opensandbox_server.services.constants import SANDBOX_MANAGED_PVCS_ANNOTATION
from opensandbox_server.services.k8s.pvc_inventory import (
    ManagedPvc,
    encode_managed_pvcs,
    managed_pvcs_from_workload,
)


def _workload(value):
    return {"metadata": {"annotations": {SANDBOX_MANAGED_PVCS_ANNOTATION: value}}}


def test_empty_inventory_round_trips_as_known_empty():
    encoded = encode_managed_pvcs([])
    assert encoded == "[]"
    assert managed_pvcs_from_workload(_workload(encoded)) == []


def test_inventory_round_trips_names_and_uids():
    pvcs = [ManagedPvc("a", "uid-a"), ManagedPvc("b", "uid-b")]
    assert managed_pvcs_from_workload(_workload(encode_managed_pvcs(pvcs))) == pvcs


def test_claim_without_uid_is_not_recorded():
    assert encode_managed_pvcs([ManagedPvc("a", "uid-a"), ManagedPvc("b", None)]) is None


@pytest.mark.parametrize(
    "workload",
    [
        None,
        object(),
        {},
        {"metadata": None},
        {"metadata": {"annotations": None}},
        {"metadata": {"annotations": {}}},
        _workload("not json"),
        _workload('{"name": "a"}'),
        _workload('["a"]'),
        _workload('[{"name": "a"}]'),
        _workload('[{"name": "", "uid": "u"}]'),
        _workload('[{"name": "a", "uid": 1}]'),
        _workload("[" * 100000),
    ],
    ids=[
        "none", "non-dict", "no-metadata", "null-metadata", "null-annotations",
        "absent", "invalid-json", "not-list", "entry-not-object", "missing-uid",
        "empty-name", "non-string-uid", "deeply-nested",
    ],
)
def test_absent_or_malformed_inventory_is_unknown(workload):
    assert managed_pvcs_from_workload(workload) is None


def test_inventory_annotation_is_not_exposed_as_extension():
    from opensandbox_server.extensions import extract_extensions_from_mapping

    assert extract_extensions_from_mapping({SANDBOX_MANAGED_PVCS_ANNOTATION: "[]"}) is None
