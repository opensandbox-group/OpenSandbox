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

import json
from types import SimpleNamespace

import pytest

from opensandbox_server.api.schema import AllocationSummary
from opensandbox_server.services.k8s.workload_mapper import (
    _build_sandbox_from_workload,
    _extract_platform_from_workload,
    allocated_pod_names,
    extract_confirmed_pool_allocation_from_workload,
)


class _WorkloadProvider:
    @staticmethod
    def get_expiration(_workload):
        return None

    @staticmethod
    def get_status(_workload):
        return {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": None,
        }

    @staticmethod
    def get_allocation(workload):
        return extract_confirmed_pool_allocation_from_workload(workload)


class TestBuildSandboxFromWorkload:
    def test_restores_extensions_from_annotations(self):
        workload = {
            "metadata": {
                "labels": {"opensandbox.io/id": "sandbox-1"},
                "annotations": {
                    "opensandbox.io/extensions.custom-label": "中文数据",
                    "opensandbox.io/access-renew-extend-seconds": "1800",
                },
                "creationTimestamp": "2026-06-22T00:00:00Z",
            },
            "spec": {"template": {"spec": {"containers": [{"image": "python:3.11", "command": ["python"]}]}}},
        }

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.extensions == {"opensandbox.extensions.custom-label": "中文数据"}

    def test_returns_confirmed_pool_allocation_for_dict_workload(self):
        sandbox = _build_sandbox_from_workload(_allocated_workload(), _WorkloadProvider())

        assert sandbox.allocation is not None
        assert sandbox.allocation.model_dump(by_alias=True) == {
            "mode": "pool",
            "poolRef": "pool-runc",
            "state": "allocated",
        }

    def test_returns_confirmed_pool_allocation_for_object_workload(self):
        workload = SimpleNamespace(
            metadata=SimpleNamespace(
                labels={"opensandbox.io/id": "sandbox-1"},
                annotations={
                    "sandbox.opensandbox.io/alloc-status": json.dumps(
                        {"pods": ["pod-1"], "poolRef": "pool-runc", "generation": 4}
                    )
                },
                finalizers=["pool.sandbox.opensandbox.io/pool-allocation"],
                deletion_timestamp=None,
                creation_timestamp="2026-06-22T00:00:00Z",
            ),
            spec=SimpleNamespace(pool_ref="pool-runc", containers=[]),
            status=SimpleNamespace(allocated=1),
        )

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.allocation is not None
        assert sandbox.allocation.pool_ref == "pool-runc"

    @pytest.mark.parametrize(
        ("name", "mutate"),
        [
            ("wrong annotation pool reference", lambda w: _set_annotation(w, {"pods": ["pod-1"], "poolRef": "other", "generation": 4})),
            ("missing annotation pool reference", lambda w: _set_annotation(w, {"pods": ["pod-1"], "generation": 4})),
            ("legacy pods-only annotation", lambda w: _set_annotation(w, {"pods": ["pod-1"]})),
            ("deleting", lambda w: w["metadata"].update({"deletionTimestamp": "2026-06-23T00:00:00Z"})),
            ("missing finalizer", lambda w: w["metadata"].update({"finalizers": []})),
            ("missing allocation annotation", lambda w: w["metadata"].update({"annotations": {}})),
            ("invalid annotation JSON", lambda w: w["metadata"]["annotations"].update({"sandbox.opensandbox.io/alloc-status": "{"})),
            ("empty pods", lambda w: _set_annotation(w, {"pods": [], "poolRef": "pool-runc", "generation": 4})),
            ("empty pod name", lambda w: _set_annotation(w, {"pods": [""], "poolRef": "pool-runc", "generation": 4})),
            ("invalid pod name", lambda w: _set_annotation(w, {"pods": ["Pod-1"], "poolRef": "pool-runc", "generation": 4})),
            ("duplicate pod names", lambda w: _set_annotation(w, {"pods": ["pod-1", "pod-1"], "poolRef": "pool-runc", "generation": 4})),
            ("allocated count mismatch", lambda w: w["status"].update({"allocated": 2})),
            ("wildcard pool reference", lambda w: w["spec"].update({"poolRef": "*"})),
            ("non-pool workload", lambda w: w["spec"].pop("poolRef")),
        ],
    )
    def test_omits_unconfirmed_pool_allocation(self, name, mutate):
        workload = _allocated_workload()
        mutate(workload)

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.allocation is None, name

    def test_renewal_generation_drift_remains_confirmed(self):
        workload = _allocated_workload()
        workload["metadata"]["generation"] = 12
        _set_annotation(
            workload,
            {"pods": ["pod-1"], "poolRef": "pool-runc", "generation": 4},
        )

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.allocation is not None
        assert sandbox.allocation.pool_ref == "pool-runc"

    @pytest.mark.parametrize(
        "annotation_key",
        [
            "sandbox.opensandbox.io/alloc-release",
            "sandbox.opensandbox.io/alloc-released",
        ],
    )
    def test_omits_allocation_when_release_state_intersects_allocation(
        self, annotation_key
    ):
        workload = _allocated_workload()
        workload["metadata"]["annotations"][annotation_key] = json.dumps(
            {"pods": ["pod-1"]}
        )

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.allocation is None

    @pytest.mark.parametrize(
        "annotation_key",
        [
            "sandbox.opensandbox.io/alloc-release",
            "sandbox.opensandbox.io/alloc-released",
        ],
    )
    def test_omits_allocation_when_release_state_is_malformed(self, annotation_key):
        workload = _allocated_workload()
        workload["metadata"]["annotations"][annotation_key] = "{"

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.allocation is None

    @pytest.mark.parametrize(
        "annotation_key",
        [
            "sandbox.opensandbox.io/alloc-release",
            "sandbox.opensandbox.io/alloc-released",
        ],
    )
    def test_returns_allocation_for_non_intersecting_release_state(self, annotation_key):
        workload = _allocated_workload()
        workload["metadata"]["annotations"][annotation_key] = json.dumps(
            {"pods": ["pod-2"]}
        )

        sandbox = _build_sandbox_from_workload(workload, _WorkloadProvider())

        assert sandbox.allocation is not None
        assert sandbox.allocation.pool_ref == "pool-runc"

    def test_delegates_pool_allocation_to_provider_instead_of_batchsandbox_annotations(self):
        class _NonPoolProvider:
            @staticmethod
            def get_expiration(_workload):
                return None

            @staticmethod
            def get_status(_workload):
                return {
                    "state": "Running",
                    "reason": "",
                    "message": "Running",
                    "last_transition_at": None,
                }

            @staticmethod
            def get_allocation(_workload):
                return None

        class _SandboxSetProvider(_NonPoolProvider):
            @staticmethod
            def get_allocation(workload):
                pool_name = workload.get("status", {}).get("sandboxSetName")
                return AllocationSummary(poolRef=pool_name) if pool_name else None

        assert _build_sandbox_from_workload(_allocated_workload(), _NonPoolProvider()).allocation is None

        custom_workload = {
            "metadata": {
                "labels": {"opensandbox.io/id": "sandbox-1"},
                "creationTimestamp": "2026-06-22T00:00:00Z",
            },
            "spec": {},
            "status": {"sandboxSetName": "kruise-sandboxset-a"},
        }
        sandbox = _build_sandbox_from_workload(custom_workload, _SandboxSetProvider())
        assert sandbox.allocation == AllocationSummary(poolRef="kruise-sandboxset-a")


def _allocated_workload(pool_ref="pool-runc"):
    return {
        "metadata": {
            "labels": {"opensandbox.io/id": "sandbox-1"},
            "annotations": {
                "sandbox.opensandbox.io/alloc-status": json.dumps(
                    {"pods": ["pod-1"], "poolRef": pool_ref, "generation": 4}
                )
            },
            "finalizers": ["pool.sandbox.opensandbox.io/pool-allocation"],
            "creationTimestamp": "2026-06-22T00:00:00Z",
        },
        "spec": {"poolRef": pool_ref, "template": None},
        "status": {"allocated": 1},
    }


def _set_annotation(workload, allocation):
    workload["metadata"]["annotations"]["sandbox.opensandbox.io/alloc-status"] = json.dumps(allocation)


class TestExtractPlatformFromWorkload:
    """Regression tests for _extract_platform_from_workload.

    The BatchSandbox CRD declares spec.template as an optional preserve-unknown-fields
    object. In pool mode, the BatchSandbox CR is created with only ``poolRef`` and
    ``taskTemplate`` under spec; the Kubernetes API server may then return the object
    with ``spec.template`` explicitly set to ``None`` (because the field is part of the
    schema but unset). Earlier code did ``spec.get("template", {}).get("spec")`` which
    crashed in that case because the default ``{}`` is only returned when the key is
    absent, not when its value is ``None``.
    """

    def test_pool_mode_workload_with_null_template_returns_none(self):
        workload = {
            "metadata": {"name": "sb-1", "namespace": "opensandbox-system"},
            "spec": {
                "replicas": 1,
                "poolRef": "pool-runc",
                "template": None,
                "taskTemplate": {},
            },
            "status": {"replicas": 1, "ready": 1, "allocated": 1},
        }
        assert _extract_platform_from_workload(workload) is None

    def test_pool_mode_workload_without_template_key_returns_none(self):
        workload = {
            "metadata": {"name": "sb-1"},
            "spec": {
                "replicas": 1,
                "poolRef": "pool-runc",
            },
        }
        assert _extract_platform_from_workload(workload) is None

    def test_template_mode_with_full_platform_returns_platform(self):
        workload = {
            "metadata": {"name": "sb-1"},
            "spec": {
                "replicas": 1,
                "template": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "amd64",
                        },
                    },
                },
            },
        }
        platform = _extract_platform_from_workload(workload)
        assert platform is not None
        assert platform.os == "linux"
        assert platform.arch == "amd64"

    def test_pod_template_alias_still_works(self):
        """Some workload types use ``podTemplate`` instead of ``template``."""
        workload = {
            "spec": {
                "podTemplate": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "arm64",
                        },
                    },
                },
            },
        }
        platform = _extract_platform_from_workload(workload)
        assert platform is not None
        assert platform.os == "linux"
        assert platform.arch == "arm64"

    def test_null_spec_returns_none(self):
        workload = {"metadata": {"name": "sb-1"}, "spec": None}
        assert _extract_platform_from_workload(workload) is None

    def test_empty_workload_returns_none(self):
        workload = {}
        assert _extract_platform_from_workload(workload) is None


_UNSET_SPEC: object = object()


def _allocation_workload(
    *,
    spec: object = _UNSET_SPEC,
    **annotations: str,
) -> dict:
    workload: dict = {"metadata": {"annotations": annotations}}
    if spec is _UNSET_SPEC:
        workload["spec"] = {"poolRef": "pool-a"}
    elif spec is not None or "spec" not in workload:
        workload["spec"] = spec
    return workload


@pytest.mark.parametrize(
    ("annotations", "expected"),
    [
        ({}, []),
        ({"sandbox.opensandbox.io/alloc-status": '{"pods":["a","b"]}'}, ["a", "b"]),
        (
            {
                "sandbox.opensandbox.io/alloc-status": '{"pods":["a","b"]}',
                "sandbox.opensandbox.io/alloc-release": '{"pods":["a"]}',
            },
            ["b"],
        ),
        (
            {
                "sandbox.opensandbox.io/alloc-status": '{"pods":["a","b","c"]}',
                "sandbox.opensandbox.io/alloc-release": '{"pods":["a"]}',
                "sandbox.opensandbox.io/alloc-released": '{"pods":["b"]}',
            },
            ["c"],
        ),
        (
            {
                "sandbox.opensandbox.io/alloc-status": '{"pods":["a"]}',
                "sandbox.opensandbox.io/alloc-release": "",
            },
            ["a"],
        ),
        (
            {
                "sandbox.opensandbox.io/alloc-status": '{"pods":["a"]}',
                "sandbox.opensandbox.io/alloc-release": "not json",
            },
            [],
        ),
        ({"sandbox.opensandbox.io/alloc-status": "not json"}, []),
    ],
    ids=["none", "allocated", "released-left-out", "release-and-released", "empty-release", "bad-release", "bad-status"],
)
def test_allocated_pod_names(annotations: dict, expected: list[str]) -> None:
    assert allocated_pod_names(_allocation_workload(**annotations)) == expected


def test_allocated_pod_names_ignores_non_dict_workloads() -> None:
    assert allocated_pod_names(None) == []
    assert allocated_pod_names(object()) == []


@pytest.mark.parametrize(
    ("workload",),
    [
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": (
                            '{"pods":["pool-pod-0"],"poolRef":"pool-a","generation":1}'
                        )
                    }
                },
                "spec": {"template": {"spec": {"containers": [{"name": "sandbox"}]}}},
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": (
                            '{"pods":["pool-pod-0"],"poolRef":"pool-a","generation":1}'
                        )
                    }
                },
                "spec": {
                    "poolRef": "",
                    "template": {"spec": {"containers": [{"name": "sandbox"}]}},
                },
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": (
                            '{"pods":["pool-pod-0"],"poolRef":"pool-a"}'
                        )
                    }
                },
                "spec": {
                    "poolRef": "pool-a",
                    "template": {"spec": {"containers": [{"name": "sandbox"}]}},
                },
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": '{"pods":["pool-pod-0"]}'
                    }
                },
                "spec": {"poolRef": "*"},
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": (
                            '{"pods":["pool-pod-0"],"poolRef":"pool-a"}'
                        )
                    }
                },
                "spec": {"poolRef": "pool-b"},
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": (
                            '{"pods":["pool-pod-0"],"poolRef":""}'
                        )
                    }
                },
                "spec": {"poolRef": "pool-a"},
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": '{"pods":["pool-pod-0"]}'
                    }
                },
                "spec": None,
            },
        ),
        (
            {
                "metadata": {
                    "annotations": {
                        "sandbox.opensandbox.io/alloc-status": '{"pods":["pool-pod-0"]}'
                    }
                },
            },
        ),
    ],
    ids=[
        "detached-after-pause-omitted-poolref",
        "detached-after-pause-empty-poolref",
        "solidified-template-with-stale-poolref",
        "auto-assign-sentinel",
        "mismatched-poolref",
        "empty-annotation-poolref",
        "null-spec",
        "missing-spec",
    ],
)
def test_allocated_pod_names_ignores_detached_or_mismatched_pool_workloads(
    workload: dict,
) -> None:
    assert allocated_pod_names(workload) == []
