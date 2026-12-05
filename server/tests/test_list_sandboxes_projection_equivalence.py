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

"""Deterministic equivalence fuzzing and hydration-bound tests for list_sandboxes projection."""

from __future__ import annotations

import random
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace
from typing import Any
from unittest.mock import MagicMock

import pytest

from opensandbox_server.api import schema
from opensandbox_server.api.schema import (
    ListSandboxesRequest,
    ListSandboxesResponse,
    PaginationRequest,
    Sandbox,
    SandboxFilter,
    SandboxStatus,
)
from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
from opensandbox_server.services.composite_service import CompositeSandboxService
from opensandbox_server.services.constants import (
    SANDBOX_ID_LABEL,
    SANDBOX_SNAPSHOT_ID_LABEL,
    SANDBOX_TENANT_LABEL,
)
from opensandbox_server.services.fast_sandbox.cr_mapping import (
    METADATA_PREFIX,
    cr_state_from_cr,
    sandbox_from_cr,
)
from opensandbox_server.services.fast_sandbox.service import FastSandboxService
from opensandbox_server.services.helpers import (
    SandboxListCandidate,
    build_list_sandboxes_response,
    paginate_sandbox_candidates,
)
from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService
from opensandbox_server.tenants.context import set_current_tenant
from opensandbox_server.tenants.models import TenantEntry

_FSB_RUNTIME_STATES = [
    "Unknown",
    "Pending",
    "Creating",
    "Ready",
    "ready",
    "Pausing",
    "Paused",
    "Resuming",
    "Stopping",
    "Stopped",
    "Failed",
    "Unavailable",
]
_FSB_DATA_PLANE_STATES = [
    "Unknown",
    "Pending",
    "Publishing",
    "Ready",
    "ready",
    "Draining",
    "Failed",
    "Unavailable",
]
_ALL_PUBLIC_STATES = [
    "Pending",
    "Running",
    "Pausing",
    "Paused",
    "Resuming",
    "Stopping",
    "Terminated",
    "Failed",
]


def _filter_by_selector(workloads: list[Any], selector: str) -> list[Any]:
    terms = [t for t in selector.split(",") if "=" in t]
    if not terms:
        return list(workloads)
    pairs = [t.split("=", 1) for t in terms]
    matched: list[Any] = []
    for workload in workloads:
        if isinstance(workload, dict):
            labels = (workload.get("metadata") or {}).get("labels") or {}
        else:
            labels = workload.metadata.labels or {}
        if all(labels.get(k) == v for k, v in pairs):
            matched.append(workload)
    return matched


def _random_timestamp_repr(rng: random.Random, base: datetime) -> str | datetime:
    offset_us = rng.choice(
        [
            0,
            0,
            1,
            -1,
            1_000_000,
            2_000_000,
            rng.randint(-10_000_000, 10_000_000),
        ]
    )
    instant = base + timedelta(microseconds=offset_us)
    fmt = rng.choice(["z", "plus2", "minus5", "dt", "nano"])
    if fmt == "z":
        return instant.strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    if fmt == "plus2":
        tz = timezone(timedelta(hours=2))
        return instant.astimezone(tz).isoformat()
    if fmt == "minus5":
        tz = timezone(timedelta(hours=-5, minutes=-30))
        return instant.astimezone(tz).isoformat()
    if fmt == "nano":
        return instant.strftime("%Y-%m-%dT%H:%M:%S.%f") + "789Z"
    return instant


def _generate_agent_workload(
    rng: random.Random,
    index: int,
    base: datetime,
    *,
    allow_object: bool = True,
) -> Any:
    sandbox_id = f"sbx-{index:03d}" if rng.random() < 0.7 else f"z-sbx-{index:03d}"
    ts = _random_timestamp_repr(rng, base)
    ts_iso = (
        ts.strftime("%Y-%m-%dT%H:%M:%SZ")
        if isinstance(ts, datetime)
        else "2026-06-01T00:00:00Z"
    )
    labels: dict[str, str] = {SANDBOX_ID_LABEL: sandbox_id}
    if rng.random() < 0.8:
        labels["team"] = rng.choice(["alpha", "beta", ""])
    if rng.random() < 0.5:
        labels["env"] = rng.choice(["prod", "dev", ""])
    if rng.random() < 0.25:
        labels[SANDBOX_SNAPSHOT_ID_LABEL] = f"snap-{index}"
    if rng.random() < 0.4:
        labels[SANDBOX_TENANT_LABEL] = rng.choice(["tenant-a", "tenant-b"])

    mode = rng.choice([None, "Running", "Suspended"])
    conditions: list[dict[str, Any]] = []
    variant = rng.randint(0, 6)
    if variant == 0:
        conditions.append(
            {
                "type": "Ready",
                "status": "True",
                "reason": "PodReady",
                "message": "ok",
                "lastTransitionTime": ts_iso,
            }
        )
    elif variant == 1:
        conditions.append(
            {
                "type": "Ready",
                "status": "False",
                "reason": rng.choice(
                    ["SandboxExpired", "PodSucceeded", "PodFailed", "Pending"]
                ),
                "message": "not ready",
                "lastTransitionTime": ts_iso,
            }
        )
    elif variant == 2:
        conditions.append(
            {
                "type": "Suspended",
                "status": rng.choice(["True", "False"]),
                "reason": "Suspended",
                "lastTransitionTime": ts_iso,
            }
        )

    workload_dict = {
        "metadata": {
            "name": sandbox_id,
            "namespace": "ns-eq",
            "creationTimestamp": ts,
            "labels": labels,
            "annotations": (
                {"opensandbox.io/ext-pool": "p1"} if rng.random() < 0.3 else {}
            ),
        },
        "spec": {
            **({"operatingMode": mode} if mode else {}),
            "shutdownTime": "2026-06-02T00:00:00Z",
            "podTemplate": {
                "spec": {
                    "containers": [
                        {
                            "name": "sandbox",
                            "image": "python:3.12",
                            "command": ["python", "-V"],
                        }
                    ]
                }
            },
        },
        "status": {"conditions": conditions},
    }
    if allow_object and rng.random() < 0.15:
        # Exercise non-dict SDK-object workload branch too.
        return SimpleNamespace(
            metadata=SimpleNamespace(
                labels=labels,
                annotations=workload_dict["metadata"]["annotations"],
                creation_timestamp=ts,
            ),
            spec=SimpleNamespace(
                containers=[
                    SimpleNamespace(image="python:3.12", command=["python", "-V"])
                ],
                template=None,
                pod_template=None,
            ),
            status={},
        )
    return workload_dict


def _generate_fsb_cr(rng: random.Random, index: int, base: datetime) -> dict[str, Any]:
    sandbox_id = f"fsb-{index:03d}"
    ts = _random_timestamp_repr(rng, base)
    ts_str = (
        ts.strftime("%Y-%m-%dT%H:%M:%S.%fZ") if isinstance(ts, datetime) else ts
    )
    labels: dict[str, str] = {}
    if rng.random() < 0.8:
        labels[f"{METADATA_PREFIX}team"] = rng.choice(["alpha", "beta", ""])
    if rng.random() < 0.5:
        labels[f"{METADATA_PREFIX}env"] = rng.choice(["prod", "dev", ""])
    if rng.random() < 0.2:
        labels[f"{METADATA_PREFIX}{METADATA_PREFIX}nested"] = "1"
    if rng.random() < 0.2:
        labels["non-prefixed-label"] = "ignored"

    gen = rng.choice([1, 2])
    obs_gen = rng.choice([0, 1, 2])
    cond_gen = rng.choice([0, 1, 2])
    rt_state = rng.choice(_FSB_RUNTIME_STATES)
    dp_state = rng.choice(_FSB_DATA_PLANE_STATES)
    cond_status = rng.choice(["True", "False"])
    has_ready_cond = rng.random() < 0.85

    return {
        "metadata": {
            "name": sandbox_id,
            "namespace": "ns-eq",
            "uid": f"uid-{index}",
            "generation": gen,
            "creationTimestamp": ts_str,
            "labels": labels,
            **(
                {"deletionTimestamp": "2026-06-01T12:00:00Z"}
                if rng.random() < 0.2
                else {}
            ),
        },
        "spec": {
            "image": "opensandbox/python:3.12",
            "poolRef": "pool-1",
            "command": ["sh"],
            "args": ["-c", "sleep 10"],
            "expireTime": "2026-06-02T00:00:00Z" if rng.random() < 0.7 else None,
        },
        "status": {
            "observedGeneration": obs_gen,
            "runtime": {"state": rt_state, "message": "rt-msg"},
            "dataPlane": {"state": dp_state},
            "conditions": (
                [
                    {
                        "type": "Ready",
                        "status": cond_status,
                        "observedGeneration": cond_gen,
                        "reason": rng.choice([None, "Ready", "Converging"]),
                        "message": rng.choice([None, "cond-msg"]),
                        "lastTransitionTime": "2026-06-01T00:00:00Z",
                    }
                ]
                if has_ready_cond
                else []
            ),
            "infraComponents": [
                {"state": rng.choice(["Ready", "Starting", "Failed", ""])}
                for _ in range(rng.randint(0, 2))
            ],
            "actionBindings": [
                {"state": rng.choice(["Ready", "Pending", "Failed", ""])}
                for _ in range(rng.randint(0, 2))
            ],
        },
    }


def _build_services(workloads: list[Any], fsb_crs: list[dict[str, Any]]):
    cfg = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-eq", workload_provider="agent-sandbox"
        ),
    )
    k8s_svc = KubernetesSandboxService.__new__(KubernetesSandboxService)
    k8s_svc.app_config = cfg
    k8s_svc.namespace = "ns-eq"
    k8s_svc._tenant_provider = None

    agent_provider = AgentSandboxProvider.__new__(AgentSandboxProvider)
    agent_provider.k8s_client = MagicMock()
    agent_provider._pod_state_from_selector = lambda _w: None  # type: ignore[method-assign]

    class _HybridProvider:
        def list_workloads(self, namespace: str, label_selector: str) -> list[Any]:
            del namespace
            return _filter_by_selector(workloads, label_selector)

        def get_expiration(self, workload: Any) -> Any:
            if isinstance(workload, dict):
                return agent_provider.get_expiration(workload)
            return None

        def get_status(self, workload: Any) -> dict[str, Any]:
            if isinstance(workload, dict):
                return agent_provider.get_status(workload)
            return {
                "state": "Running",
                "reason": "PodReady",
                "message": "ok",
                "last_transition_at": workload.metadata.creation_timestamp,
            }

    k8s_svc.workload_provider = _HybridProvider()

    fsb_svc = FastSandboxService(cfg, fastpath_client=MagicMock())
    cr_reader = MagicMock()
    cr_reader.list.return_value = fsb_crs
    fsb_svc._cr_reader = cr_reader

    composite = CompositeSandboxService(kubernetes=k8s_svc, fsb=fsb_svc)
    return k8s_svc, fsb_svc, composite


def _reference_composite_list(
    k8s_svc: KubernetesSandboxService,
    fsb_svc: FastSandboxService,
    request: ListSandboxesRequest,
) -> ListSandboxesResponse:
    metadata = request.filter.metadata if request.filter else None
    objects = k8s_svc.list_sandbox_objects(metadata=metadata) + fsb_svc.list_sandbox_objects()
    objects.sort(key=lambda sandbox: sandbox.id)
    return build_list_sandboxes_response(objects, request)


def _dump(resp: ListSandboxesResponse) -> str:
    return resp.model_dump_json(by_alias=True, exclude_none=True)


def test_fsb_cr_state_projection_matches_full_sandbox_from_cr_exhaustively() -> None:
    rng = random.Random(20261205)
    base = datetime(2026, 6, 1, 0, 0, 0, tzinfo=timezone.utc)
    for idx in range(500):
        cr = _generate_fsb_cr(rng, idx, base)
        assert cr_state_from_cr(cr) == sandbox_from_cr(cr).status.state


def test_deterministic_equivalence_fuzzing_across_k8s_fsb_and_composite() -> None:
    rng = random.Random(424242)
    base = datetime(2026, 6, 1, 12, 0, 0, tzinfo=timezone.utc)

    metadata_choices: list[dict[str, str] | None] = [
        None,
        {"team": "alpha"},
        {"team": ""},
        {"team": "beta", "env": ""},
        {SANDBOX_ID_LABEL: "sbx-001"},
        {"non-prefixed-label": "ignored"},
        {f"{METADATA_PREFIX}nested": "1"},
    ]

    for trial in range(60):
        n_k8s = rng.choice([0, 1, 10, 25])
        n_fsb = rng.choice([0, 1, 10, 25])
        workloads = [_generate_agent_workload(rng, i, base) for i in range(n_k8s)]
        fsb_crs = [_generate_fsb_cr(rng, i, base) for i in range(n_fsb)]
        k8s_svc, fsb_svc, composite = _build_services(workloads, fsb_crs)

        tenant_name = rng.choice([None, "tenant-a", "tenant-b"])
        if tenant_name is not None:
            set_current_tenant(TenantEntry(name=tenant_name, namespace="ns-eq"))
        try:
            for _ in range(8):
                raw_states = (
                    None
                    if rng.random() < 0.4
                    else [
                        s.upper() if rng.random() < 0.5 else s.lower()
                        for s in rng.sample(_ALL_PUBLIC_STATES, k=rng.randint(1, 3))
                    ]
                )
                meta_filter = rng.choice(metadata_choices)
                pagination = (
                    None
                    if rng.random() < 0.15
                    else PaginationRequest(
                        page=rng.choice([1, 2, 3, 10]),
                        page_size=rng.choice([1, 5, 20]),
                    )
                )
                req = ListSandboxesRequest(
                    filter=SandboxFilter(state=raw_states, metadata=meta_filter),
                    pagination=pagination,
                )

                # 1. Standalone K8s equivalence
                k8s_ref = build_list_sandboxes_response(
                    k8s_svc.list_sandbox_objects(metadata=meta_filter), req
                )
                assert _dump(k8s_svc.list_sandboxes(req)) == _dump(k8s_ref), (
                    f"K8s mismatch on trial {trial}"
                )

                # 2. Standalone FastSandbox equivalence
                fsb_ref = build_list_sandboxes_response(
                    fsb_svc.list_sandbox_objects(), req
                )
                assert _dump(fsb_svc.list_sandboxes(req)) == _dump(fsb_ref), (
                    f"FSB mismatch on trial {trial}"
                )

                # 3. Composite global merge/sort/page equivalence
                comp_ref = _reference_composite_list(k8s_svc, fsb_svc, req)
                assert _dump(composite.list_sandboxes(req)) == _dump(comp_ref), (
                    f"Composite mismatch on trial {trial}"
                )
        finally:
            set_current_tenant(None)


def test_projection_hydrates_only_requested_page_and_skips_non_matching_status(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    rng = random.Random(99)
    base = datetime(2026, 6, 1, 0, 0, 0, tzinfo=timezone.utc)
    workloads = []
    for i in range(60):
        w = _generate_agent_workload(rng, i, base, allow_object=False)
        w["metadata"]["labels"] = {
            SANDBOX_ID_LABEL: f"sbx-{i:03d}",
            "team": "match" if i < 15 else "skip",
            "tag": "" if i < 15 else "non-empty",
        }
        w["metadata"]["creationTimestamp"] = (
            base + timedelta(seconds=i)
        ).strftime("%Y-%m-%dT%H:%M:%SZ")
        w["status"] = {
            "conditions": [
                {
                    "type": "Ready",
                    "status": "True",
                    "reason": "PodReady",
                    "lastTransitionTime": "2026-06-01T00:00:00Z",
                }
            ]
        }
        workloads.append(w)

    fsb_crs = []
    for i in range(60):
        cr = _generate_fsb_cr(rng, i, base)
        cr["metadata"]["labels"] = {
            f"{METADATA_PREFIX}team": "match" if i < 15 else "skip",
            f"{METADATA_PREFIX}tag": "" if i < 15 else "non-empty",
        }
        cr["metadata"]["creationTimestamp"] = (
            base + timedelta(seconds=i)
        ).strftime("%Y-%m-%dT%H:%M:%SZ")
        fsb_crs.append(cr)

    k8s_svc, _fsb_svc, composite = _build_services(workloads, fsb_crs)
    orig_get_status = k8s_svc.workload_provider.get_status
    status_calls: list[str] = []

    def tracked_get_status(w: Any) -> dict[str, Any]:
        status_calls.append(w["metadata"]["labels"][SANDBOX_ID_LABEL])
        return orig_get_status(w)

    k8s_svc.workload_provider.get_status = tracked_get_status  # type: ignore[method-assign]

    orig_init = schema.Sandbox.__init__
    sandbox_inits = 0

    def tracked_init(self: Sandbox, *args: Any, **kwargs: Any) -> None:
        nonlocal sandbox_inits
        sandbox_inits += 1
        orig_init(self, *args, **kwargs)

    monkeypatch.setattr(schema.Sandbox, "__init__", tracked_init)

    # 1. Unfiltered page_size=5 over 120 CRs -> exactly 5 Sandbox models built,
    # and get_status runs only for K8s winners on that page.
    resp_unfiltered = composite.list_sandboxes(
        ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=5))
    )
    assert resp_unfiltered.pagination.total_items == 120
    assert len(resp_unfiltered.items) == 5
    assert sandbox_inits == 5
    assert len(status_calls) <= 5

    # 2. Metadata + State filter: workloads failing metadata={"tag": ""} must
    # never invoke get_status, and page winners must not call get_status twice.
    sandbox_inits = 0
    status_calls.clear()
    resp_filtered = composite.list_sandboxes(
        ListSandboxesRequest(
            filter=SandboxFilter(metadata={"team": "match", "tag": ""}, state=["Running"]),
            pagination=PaginationRequest(page=1, page_size=5),
        )
    )
    assert len(resp_filtered.items) <= 5
    assert sandbox_inits == len(resp_filtered.items)
    assert set(status_calls) == {f"sbx-{i:03d}" for i in range(15)}
    assert len(status_calls) == 15  # Once per metadata-matching K8s CR, never twice


def test_paginate_candidates_handles_naive_and_none_timestamps() -> None:
    def _mk(sid: str, dt: datetime | None) -> SandboxListCandidate:
        return SandboxListCandidate(
            sandbox_id=sid,
            created_at=dt,
            hydrate=lambda: Sandbox.model_construct(
                id=sid,
                status=SandboxStatus(state="Running"),
                created_at=dt or datetime.min,
            ),
        )

    candidates = [
        _mk("none-id", None),
        _mk("naive-old", datetime(2026, 1, 1, 0, 0, 0)),
        _mk("naive-new", datetime(2026, 1, 2, 0, 0, 0)),
    ]
    resp = paginate_sandbox_candidates(
        candidates, ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=10))
    )
    assert [item.id for item in resp.items] == ["naive-new", "naive-old", "none-id"]
