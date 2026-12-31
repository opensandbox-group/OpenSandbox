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

from __future__ import annotations

import asyncio
import hashlib
from typing import Any

from kubernetes import client
from kubernetes.client.exceptions import ApiException
from kubernetes.config.config_exception import ConfigException

from app.config import Settings
from app.k8s_client import load_core_v1
from app.tenants import load_tenants

SANDBOX_ID_LABEL = "opensandbox.io/id"
BATCHSANDBOX_NAME_LABEL = "batch-sandbox.sandbox.opensandbox.io/name"


def primary_pod_name_for_sandbox(sandbox_id: str) -> str:
    sid = sandbox_id.strip()
    if sid.endswith("-0"):
        return sid
    return f"{sid}-0"


def pod_name_candidates_for_sandbox(sandbox_id: str) -> list[str]:
    sid = sandbox_id.strip()
    if not sid:
        return []
    primary = primary_pod_name_for_sandbox(sid)
    if primary == sid:
        return [sid]
    return [primary, sid]


def _target_namespaces(settings: Settings, tenant_filter: str | None) -> list[tuple[str, str]]:
    tenants = load_tenants(settings.tenants_toml_path)
    if tenant_filter:
        tenants = [t for t in tenants if t.name == tenant_filter]
    pairs = [(t.name, t.namespace) for t in tenants]
    if tenant_filter and tenant_filter != "system":
        return pairs
    system_ns = settings.bff_k8s_system_namespace
    if not any(ns == system_ns for _, ns in pairs):
        pairs.append(("system", system_ns))
    return pairs


def _pod_row(pod: Any, tenant: str, namespace: str) -> dict[str, Any]:
    labels = pod.metadata.labels or {}
    status = pod.status
    phase = status.phase if status else "Unknown"
    ready = "Unknown"
    if status and status.container_statuses:
        ready = all(c.ready for c in status.container_statuses if c)
    return {
        "tenant": tenant,
        "namespace": namespace,
        "name": pod.metadata.name,
        "sandboxId": labels.get(SANDBOX_ID_LABEL) or labels.get(BATCHSANDBOX_NAME_LABEL),
        "phase": phase,
        "nodeName": pod.spec.node_name,
        "podIP": status.pod_ip if status else None,
        "startTime": pod.metadata.creation_timestamp.isoformat() if pod.metadata.creation_timestamp else None,
        "ready": ready,
        "labels": {k: v for k, v in labels.items() if k.startswith("opensandbox.io/") or k.startswith("app.kubernetes.io/")},
    }


def _list_sandbox_pods(v1: Any, namespace: str, sandbox_id: str, *, limit: int | None = None) -> list[client.V1Pod]:
    by_name: dict[str, client.V1Pod] = {}
    for label in (SANDBOX_ID_LABEL, BATCHSANDBOX_NAME_LABEL):
        pods = v1.list_namespaced_pod(namespace=namespace, label_selector=f"{label}={sandbox_id}", limit=limit)
        for pod in pods.items:
            if not pod.metadata.name or (pod.metadata.labels or {}).get(label) != sandbox_id:
                continue
            by_name[pod.metadata.name] = pod
            if limit is not None and len(by_name) >= limit:
                return list(by_name.values())
    return list(by_name.values())


def _list_workloads_sync(
    settings: Settings,
    *,
    tenant_filter: str | None,
    namespace_filter: str | None,
    sandbox_id: str | None,
    limit: int,
) -> list[dict[str, Any]]:
    v1 = load_core_v1()
    rows: list[dict[str, Any]] = []
    for tenant_name, namespace in _target_namespaces(settings, tenant_filter):
        if namespace_filter and namespace != namespace_filter:
            continue
        if sandbox_id:
            pods = _list_sandbox_pods(v1, namespace, sandbox_id, limit=limit - len(rows))
        else:
            pods = v1.list_namespaced_pod(namespace=namespace, limit=limit).items
        # Older Pods may only be identifiable by their original sandbox-based name.
        if sandbox_id and not pods:
            for pod_name in pod_name_candidates_for_sandbox(sandbox_id):
                try:
                    pod = v1.read_namespaced_pod(name=pod_name, namespace=namespace)
                except Exception:
                    continue
                pods.append(pod)
                break
        for pod in pods:
            rows.append(_pod_row(pod, tenant_name, namespace))
            if len(rows) >= limit:
                return rows
    return rows


def _k8s_list_error(exc: Exception) -> dict[str, Any]:
    if isinstance(exc, ConfigException):
        return {
            "items": [],
            "message": str(exc),
            "errorCode": "K8S_CONFIG",
        }
    if isinstance(exc, ApiException):
        body = exc.body if isinstance(exc.body, str) else str(exc.body or exc.reason or exc)
        return {
            "items": [],
            "message": body,
            "errorCode": "K8S_API_ERROR",
        }
    return {
        "items": [],
        "message": str(exc),
        "errorCode": "K8S_ERROR",
    }


def _event_last_time(ev: Any) -> Any:
    # events.k8s.io/v1 reporters (e.g. kube-scheduler) leave the legacy
    # timestamps empty and record eventTime / series.lastObservedTime instead.
    series_last = ev.series.last_observed_time if ev.series else None
    return ev.last_timestamp or series_last or ev.event_time


def _event_sort_key(ev: Any) -> Any:
    return _event_last_time(ev) or ev.metadata.creation_timestamp


def _list_namespace_events(v1: Any, namespace: str, *, page_size: int, max_pages: int) -> list[Any]:
    collected: list[Any] = []
    continue_token: str | None = None
    for _ in range(max_pages):
        resp = v1.list_namespaced_event(
            namespace=namespace,
            limit=page_size,
            _continue=continue_token,
        )
        collected.extend(resp.items)
        continue_token = resp.metadata._continue
        if not continue_token:
            break
    collected.sort(key=_event_sort_key, reverse=True)
    return collected


def _paused_dedicated_pod_name(v1: Any, namespace: str, sandbox_id: str) -> str | None:
    try:
        snapshot = client.CustomObjectsApi(v1.api_client).get_namespaced_custom_object(
            "sandbox.opensandbox.io", "v1alpha1", namespace, "sandboxsnapshots", f"{sandbox_id}-pause",
        )
    except ApiException as exc:
        if exc.status in (403, 404):
            return None  # Snapshot access is optional on older installations.
        raise
    source = snapshot.get("status", {}).get("sourcePodName")
    if not source or snapshot.get("spec", {}).get("sandboxName") != sandbox_id:
        return None
    for ref in snapshot["metadata"].get("ownerReferences", []):
        if ref.get("controller") and ref["kind"] == "BatchSandbox" and ref["name"] == sandbox_id:
            # Pool Pods can be reassigned. Only a dedicated replica's name carries
            # its BatchSandbox UID hash, and pause is supported for replica zero.
            suffix = hashlib.sha256(ref["uid"].encode()).hexdigest()[:16]
            if source.endswith(f"-{suffix}-0"):
                return source
    return None


def _pod_names_for_sandbox(v1: Any, namespace: str, sandbox_id: str) -> set[str]:
    names = set(pod_name_candidates_for_sandbox(sandbox_id))
    try:
        pods = _list_sandbox_pods(v1, namespace, sandbox_id)
        names.update(pod.metadata.name for pod in pods)
    except ApiException:
        raise
    except Exception:
        return names
    if not pods and (paused_name := _paused_dedicated_pod_name(v1, namespace, sandbox_id)):
        names.add(paused_name)
    return names


def _event_matches_sandbox(ev: Any, pod_names: set[str]) -> bool:
    obj = ev.involved_object
    if not obj or obj.kind != "Pod" or not obj.name:
        return False
    return obj.name in pod_names


def _event_row(ev: Any, tenant: str, namespace: str) -> dict[str, Any]:
    obj = ev.involved_object
    first = ev.first_timestamp or ev.event_time
    last = _event_last_time(ev)
    count = ev.count
    if count is None and ev.series is not None:
        count = ev.series.count
    return {
        "tenant": tenant,
        "namespace": namespace,
        "type": ev.type,
        "reason": ev.reason,
        "message": ev.message,
        "count": count,
        "firstTimestamp": first.isoformat() if first else None,
        "lastTimestamp": last.isoformat() if last else None,
        "involvedObject": {
            "kind": obj.kind if obj else None,
            "name": obj.name if obj else None,
        },
    }


def _list_events_sync(
    settings: Settings,
    *,
    tenant_filter: str | None,
    namespace_filter: str | None,
    sandbox_id: str | None,
    limit: int,
) -> list[dict[str, Any]]:
    v1 = load_core_v1()
    rows: list[dict[str, Any]] = []
    page_size = min(max(limit, 50), 300)
    max_pages = 8
    for tenant_name, namespace in _target_namespaces(settings, tenant_filter):
        if namespace_filter and namespace != namespace_filter:
            continue
        pod_names: set[str] | None = None
        if sandbox_id:
            pod_names = _pod_names_for_sandbox(v1, namespace, sandbox_id)
        events = _list_namespace_events(v1, namespace, page_size=page_size, max_pages=max_pages)
        for ev in events:
            if pod_names is not None and not _event_matches_sandbox(ev, pod_names):
                continue
            rows.append(_event_row(ev, tenant_name, namespace))
            if len(rows) >= limit:
                return rows
    return rows


async def list_workloads(
    settings: Settings,
    *,
    tenant: str | None = None,
    namespace: str | None = None,
    sandbox_id: str | None = None,
    limit: int = 200,
) -> dict[str, Any]:
    if not settings.bff_k8s_probe_enabled:
        return {
            "items": [],
            "disabled": True,
            "message": "Set BFF_K8S_PROBE_ENABLED=true and configure RBAC",
        }
    capped = min(limit, 500)
    try:
        items = await asyncio.to_thread(
            _list_workloads_sync,
            settings,
            tenant_filter=tenant,
            namespace_filter=namespace,
            sandbox_id=sandbox_id,
            limit=capped,
        )
    except (ConfigException, ApiException, RuntimeError) as exc:
        return {**_k8s_list_error(exc), "totalItems": 0}
    except Exception as exc:
        return {**_k8s_list_error(exc), "totalItems": 0}
    return {"items": items, "totalItems": len(items)}


async def list_events(
    settings: Settings,
    *,
    tenant: str | None = None,
    namespace: str | None = None,
    sandbox_id: str | None = None,
    limit: int = 100,
) -> dict[str, Any]:
    if not settings.bff_k8s_probe_enabled:
        return {
            "items": [],
            "disabled": True,
            "message": "Set BFF_K8S_PROBE_ENABLED=true and configure RBAC",
        }
    capped = min(limit, 300)
    try:
        items = await asyncio.to_thread(
            _list_events_sync,
            settings,
            tenant_filter=tenant,
            namespace_filter=namespace,
            sandbox_id=sandbox_id,
            limit=capped,
        )
    except (ConfigException, ApiException, RuntimeError) as exc:
        return {**_k8s_list_error(exc), "totalItems": 0}
    except Exception as exc:
        return {**_k8s_list_error(exc), "totalItems": 0}
    return {"items": items, "totalItems": len(items)}
