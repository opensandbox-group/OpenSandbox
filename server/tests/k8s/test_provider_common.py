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
from fastapi import HTTPException

from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.api.schema import ImageSpec
from opensandbox_server.services.k8s.provider_common import (
    _build_execd_init_container,
    _build_main_container,
    _container_to_dict,
    _translate_resource_limits_for_k8s,
    _workload_platform_constraint_scope,
)


def _analyzer(pod_spec):
    """Return whether pod_spec has nodeSelector / nodeName (platform constraints)."""
    has_platform = bool(pod_spec.get("nodeSelector") or pod_spec.get("nodeName"))
    has_non_platform = bool(pod_spec.get("affinity"))
    return has_platform, has_non_platform


def test_translate_resource_limits_passes_gpu_count():
    result = _translate_resource_limits_for_k8s(
        {"cpu": "1", "memory": "1Gi", "gpu": "2"}
    )
    assert result["nvidia.com/gpu"] == "2"


def test_translate_resource_limits_strips_raw_gpu_key():
    # Regression guard: the raw "gpu" key must not leak into the pod's
    # V1ResourceRequirements where Kubernetes would treat it as an
    # unknown extended resource.
    result = _translate_resource_limits_for_k8s({"gpu": "2"})
    assert "gpu" not in result
    assert result == {"nvidia.com/gpu": "2"}


def test_translate_resource_limits_preserves_cpu_memory():
    result = _translate_resource_limits_for_k8s({"cpu": "500m", "memory": "512Mi"})
    assert result == {"cpu": "500m", "memory": "512Mi"}


def test_translate_resource_limits_no_gpu_key_unchanged():
    inputs = {"cpu": "2", "memory": "4Gi"}
    result = _translate_resource_limits_for_k8s(inputs)
    assert result == inputs
    # Must be a new dict — callers pass it to both limits= and requests=,
    # and we don't want surprise mutation of the input.
    assert result is not inputs


@pytest.mark.parametrize(
    "aliases",
    [{"disk": "10G"}, {"storage": "10G"}, {"ephemeral-storage": "10G"}],
    ids=["disk", "storage", "ephemeral-storage"],
)
def test_translate_resource_limits_normalizes_disk_aliases(aliases):
    # The portable disk-quota key must land on the canonical Kubernetes
    # container storage resource instead of an unknown resource key the
    # API server would reject.
    result = _translate_resource_limits_for_k8s({**aliases, "cpu": "500m"})
    assert result == {"cpu": "500m", "ephemeral-storage": "10G"}
    for alias in ("disk", "storage"):
        assert alias not in result


def test_translate_resource_limits_disk_alias_precedence():
    # Same precedence as the Docker runtime and the Windows profile:
    # disk > storage > ephemeral-storage.
    result = _translate_resource_limits_for_k8s(
        {"disk": "10G", "storage": "20G", "ephemeral-storage": "30G"}
    )
    assert result == {"ephemeral-storage": "10G"}


def test_translate_resource_limits_canonical_disk_key_wins_over_alias():
    result = _translate_resource_limits_for_k8s(
        {"disk": "10G", "ephemeral-storage": "30G"}
    )
    assert result == {"ephemeral-storage": "10G"}


def test_translate_resource_limits_rejects_all():
    with pytest.raises(HTTPException) as excinfo:
        _translate_resource_limits_for_k8s({"gpu": "all"})
    assert excinfo.value.status_code == 400
    detail = excinfo.value.detail
    assert detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
    assert "positive integer" in detail["message"]


@pytest.mark.parametrize("bad_value", ["0", "-1", "bad", ""])
def test_translate_resource_limits_drops_invalid_gpu(bad_value):
    result = _translate_resource_limits_for_k8s(
        {"cpu": "1", "gpu": bad_value}
    )
    assert "nvidia.com/gpu" not in result
    assert "gpu" not in result
    assert result == {"cpu": "1"}


def test_translate_resource_limits_empty_dict():
    assert _translate_resource_limits_for_k8s({}) == {}


@pytest.mark.parametrize("workload", [
    {"spec": {"template": None, "poolRef": "pool-runc"}},  # key exists, value None (pool mode)
    {"spec": {"poolRef": "pool-runc"}},                    # key absent entirely
    {"spec": None},                                         # spec itself is None
    {},                                                     # empty workload
    {"spec": {"template": {"spec": None}}},                # template present, inner spec is None
])
def test_platform_constraint_scope_no_crash_on_null_fields(workload):
    # Regression: chained .get(key, {}) raises AttributeError when any level
    # is explicitly None.  `or {}` must handle all these shapes safely.
    result = _workload_platform_constraint_scope(workload, "template", _analyzer)
    assert result == (False, False)


def test_platform_constraint_scope_detects_node_selector():
    workload = {
        "spec": {
            "template": {
                "spec": {
                    "nodeSelector": {"kubernetes.io/arch": "amd64"},
                }
            }
        }
    }
    has_platform, has_non_platform = _workload_platform_constraint_scope(
        workload, "template", _analyzer
    )
    assert has_platform is True
    assert has_non_platform is False


def test_platform_constraint_scope_pod_template_key_alias():
    # AgentSandbox uses "podTemplate" instead of "template"
    workload = {
        "spec": {
            "podTemplate": {
                "spec": {"nodeSelector": {"kubernetes.io/os": "linux"}}
            }
        }
    }
    has_platform, _ = _workload_platform_constraint_scope(
        workload, "podTemplate", _analyzer
    )
    assert has_platform is True


# ---------------------------------------------------------------------------
# OSEP-0013 bwrap injection and opt-in security context
# ---------------------------------------------------------------------------

def test_execd_init_container_copies_bwrap_to_shared_volume():
    container = _build_execd_init_container("execd:test", None)
    script = container.args[0]
    assert "cp /usr/local/bin/bwrap /opt/opensandbox/bwrap" in script
    assert "chmod +x /opt/opensandbox/bwrap" in script


def test_isolation_opt_in_serializes_security_context_and_upper_mount():
    container = _build_main_container(
        image_spec=ImageSpec(uri="ubuntu:test"),
        entrypoint=["sleep", "600"],
        env={},
        resource_limits={"cpu": "1", "memory": "512Mi"},
        isolation_enabled=True,
    )
    manifest = _container_to_dict(container)
    security_context = manifest["securityContext"]
    assert security_context["capabilities"]["add"] == ["SYS_ADMIN"]
    assert security_context["seccompProfile"] == {"type": "Unconfined"}
    assert security_context["appArmorProfile"] == {"type": "Unconfined"}
    assert manifest["volumeMounts"][-1] == {
        "name": "isolation-upper",
        "mountPath": "/var/lib/execd/isolation",
    }


def test_isolation_opt_in_preserves_network_policy_capabilities():
    container = _build_main_container(
        image_spec=ImageSpec(uri="ubuntu:test"),
        entrypoint=["sleep", "600"],
        env={},
        resource_limits={"cpu": "1", "memory": "512Mi"},
        has_network_policy=True,
        isolation_enabled=True,
    )
    security_context = _container_to_dict(container)["securityContext"]
    assert "NET_ADMIN" in security_context["capabilities"]["drop"]
    assert "SYS_ADMIN" in security_context["capabilities"]["add"]


def test_isolation_disabled_does_not_add_privileges_or_upper_mount():
    container = _build_main_container(
        image_spec=ImageSpec(uri="ubuntu:test"),
        entrypoint=["sleep", "600"],
        env={},
        resource_limits={"cpu": "1", "memory": "512Mi"},
    )
    manifest = _container_to_dict(container)
    assert "securityContext" not in manifest
    assert all(mount["name"] != "isolation-upper" for mount in manifest["volumeMounts"])
