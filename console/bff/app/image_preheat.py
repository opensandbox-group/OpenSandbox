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

"""One-shot node image preheat. Pods pull a catalog image and then exit."""

from __future__ import annotations

import hashlib
import uuid
from typing import Any, Protocol

from app.config import Settings
from app.image_catalog import actor_label, get_image
from app.tenants import get_tenant_by_name

PREHEAT_LABEL = "opensandbox.io/image-preheat"
PREHEAT_ID_LABEL = "opensandbox.io/preheat-id"
CATALOG_IMAGE_LABEL = "opensandbox.io/catalog-image-id"
PAUSE_IMAGE = "registry.k8s.io/pause:3.9"
MAX_PREHEAT_NODES = 20
_CONTROL_PLANE_TAINTS = frozenset(
    {
        "node-role.kubernetes.io/control-plane",
        "node-role.kubernetes.io/master",
    }
)
# Pull-only probe: image layers are fetched; a missing command yields a benign start failure.
PULL_PROBE_COMMAND = ["/.opensandbox-console-preheat-probe-not-present"]
ACTIVE_DEADLINE_SECONDS = 1200
PULL_FAILURE_REASONS = {
    "ErrImagePull",
    "ImagePullBackOff",
    "InvalidImageName",
    "CreateContainerConfigError",
}
_TENANT_FORBIDDEN_TAINT_EFFECTS = frozenset({"NoSchedule", "NoExecute"})
# These reasons are produced after the image is already on the node. The noop
# command is expected to fail here, so they mean the pull succeeded.
POST_PULL_REASONS = {"StartError", "CreateContainerError", "RunContainerError"}
_TERMINAL = {"succeeded", "failed"}


class ImagePreheatError(Exception):
    def __init__(self, status_code: int, code: str, message: str) -> None:
        self.status_code = status_code
        self.code = code
        self.message = message
        super().__init__(message)


class PreheatHistoryStore(Protocol):
    def available(self) -> bool: ...

    def insert_nodes(self, rows: list[dict[str, Any]]) -> None: ...

    def list_for_image(self, image_id: str, tenant: str | None) -> list[dict[str, Any]]: ...

    def mark(self, row_id: str, state: str, message: str) -> bool: ...


class PostgresPreheatHistory:
    def available(self) -> bool:
        from app.history.store import history_pool_available

        return history_pool_available()

    def insert_nodes(self, rows: list[dict[str, Any]]) -> None:
        from app.history.store import insert_image_preheats

        insert_image_preheats(rows)

    def list_for_image(self, image_id: str, tenant: str | None) -> list[dict[str, Any]]:
        from app.history.store import list_image_preheats

        return list_image_preheats(image_id, tenant)

    def mark(self, row_id: str, state: str, message: str) -> bool:
        from app.history.store import mark_image_preheat

        return mark_image_preheat(row_id, state, message)


class PreheatClient(Protocol):
    def list_nodes(self) -> list[dict[str, Any]]: ...

    def service_account_pull_secrets(self, namespace: str) -> list[str]: ...

    def create_pod(self, namespace: str, body: dict[str, Any]) -> None: ...

    def list_pods(self, namespace: str, label_selector: str) -> list[dict[str, Any]]: ...

    def delete_pod(self, namespace: str, name: str) -> None: ...


def _is_control_plane_node(node: dict[str, Any]) -> bool:
    for taint in node.get("taints") or []:
        if isinstance(taint, dict) and str(taint.get("key") or "").strip() in _CONTROL_PLANE_TAINTS:
            return True
    return False


def _has_tenant_forbidden_taint(node: dict[str, Any]) -> bool:
    for taint in node.get("taints") or []:
        if not isinstance(taint, dict):
            continue
        if str(taint.get("effect") or "").strip() in _TENANT_FORBIDDEN_TAINT_EFFECTS:
            return True
    return False


def schedulable_nodes(nodes: list[dict[str, Any]], *, allow_tainted: bool = True) -> list[dict[str, Any]]:
    return [
        node
        for node in nodes
        if node.get("ready")
        and not node.get("unschedulable")
        and not _is_control_plane_node(node)
        and (allow_tainted or not _has_tenant_forbidden_taint(node))
    ]


def _public_node(node: dict[str, Any]) -> dict[str, Any] | None:
    name = str(node.get("name") or "").strip()
    if not name:
        return None
    taints: list[dict[str, str]] = []
    for item in node.get("taints") or []:
        if not isinstance(item, dict):
            continue
        key = str(item.get("key") or "").strip()
        if not key:
            continue
        taints.append(
            {
                "key": key,
                "value": str(item.get("value") or ""),
                "effect": str(item.get("effect") or ""),
            }
        )
    return {"name": name, "taints": taints}


def resolve_preheat_tenant(
    payload: dict[str, Any],
    tenants_path: str,
    requested: str | None,
) -> tuple[str, str]:
    role = payload.get("role")
    if role == "tenant":
        name = str(payload.get("tenant") or "")
        namespace = str(payload.get("namespace") or "")
        if requested and requested != name:
            raise ImagePreheatError(403, "FORBIDDEN", "只能预热自己的租户")
        if not name or not namespace:
            raise ImagePreheatError(400, "INVALID_TENANT", "会话里没有租户")
        return name, namespace
    if role == "admin":
        tenant_name = (requested or "").strip()
        if not tenant_name:
            raise ImagePreheatError(400, "TENANT_REQUIRED", "请选择租户")
        record = get_tenant_by_name(tenants_path, tenant_name)
        if record is None:
            raise ImagePreheatError(404, "TENANT_NOT_FOUND", "租户不存在")
        return record.name, record.namespace
    raise ImagePreheatError(403, "FORBIDDEN", "需要登录")


def pod_name(preheat_id: str, node_name: str) -> str:
    digest = hashlib.sha256(f"{preheat_id}/{node_name}".encode()).hexdigest()[:12]
    return f"preheat-{digest}"


def build_preheat_pod(
    *,
    preheat_id: str,
    image_id: str,
    image_uri: str,
    node_name: str,
    namespace: str,
    pull_secrets: list[str],
    pause_image: str = PAUSE_IMAGE,
) -> dict[str, Any]:
    hardened_sc = {
        "allowPrivilegeEscalation": False,
        "readOnlyRootFilesystem": True,
        "runAsNonRoot": True,
        "runAsUser": 65534,
        "capabilities": {"drop": ["ALL"]},
    }
    spec: dict[str, Any] = {
        "restartPolicy": "Never",
        "activeDeadlineSeconds": ACTIVE_DEADLINE_SECONDS,
        "nodeName": node_name,
        "automountServiceAccountToken": False,
        "securityContext": {
            "runAsNonRoot": True,
            "seccompProfile": {"type": "RuntimeDefault"},
        },
        "initContainers": [
            {
                "name": "pull",
                "image": image_uri,
                "imagePullPolicy": "Always",
                "command": list(PULL_PROBE_COMMAND),
                "securityContext": hardened_sc,
                "resources": {
                    "requests": {"cpu": "100m", "memory": "512Mi"},
                    "limits": {"cpu": "100m", "memory": "512Mi"},
                },
            }
        ],
        "containers": [
            {
                "name": "pause",
                "image": (pause_image or PAUSE_IMAGE).strip() or PAUSE_IMAGE,
                "securityContext": hardened_sc,
                "resources": {
                    "requests": {"cpu": "10m", "memory": "16Mi"},
                    "limits": {"cpu": "50m", "memory": "32Mi"},
                },
            }
        ],
    }
    if pull_secrets:
        spec["imagePullSecrets"] = [{"name": name} for name in pull_secrets]
    return {
        "apiVersion": "v1",
        "kind": "Pod",
        "metadata": {
            "name": pod_name(preheat_id, node_name),
            "namespace": namespace,
            "labels": {
                PREHEAT_LABEL: "true",
                PREHEAT_ID_LABEL: preheat_id,
                CATALOG_IMAGE_LABEL: image_id,
            },
        },
        "spec": spec,
    }


def interpret_pod(pod: dict[str, Any]) -> dict[str, str]:
    init_statuses = pod.get("initContainerStatuses")
    if isinstance(init_statuses, list) and init_statuses:
        probe = init_statuses[0] if isinstance(init_statuses[0], dict) else {}
        if str(probe.get("imageId") or "").strip():
            return {"state": "succeeded", "message": ""}
        waiting_reason = str(probe.get("waitingReason") or "")
        terminated_reason = str(probe.get("terminatedReason") or "")
        exit_code = probe.get("exitCode")
        message = str(probe.get("waitingMessage") or "") or str(probe.get("terminatedMessage") or "")
        if waiting_reason in PULL_FAILURE_REASONS or terminated_reason in PULL_FAILURE_REASONS:
            reason = waiting_reason or terminated_reason
            return {"state": "failed", "message": message or reason}
        if (
            waiting_reason in POST_PULL_REASONS
            or terminated_reason in POST_PULL_REASONS
            or exit_code == 127
        ):
            return {"state": "succeeded", "message": ""}
        if terminated_reason or (exit_code is not None and exit_code != 0):
            return {"state": "failed", "message": message or terminated_reason or f"exitCode={exit_code}"}
        if pod.get("phase") == "Failed":
            reason = waiting_reason or terminated_reason or str(pod.get("podReason") or "")
            return {"state": "failed", "message": message or reason or "拉取未完成"}
        return {"state": "pulling", "message": ""}
    if str(pod.get("imageId") or "").strip():
        return {"state": "succeeded", "message": ""}
    waiting_reason = str(pod.get("waitingReason") or "")
    terminated_reason = str(pod.get("terminatedReason") or "")
    message = str(pod.get("waitingMessage") or "") or str(pod.get("terminatedMessage") or "")
    if waiting_reason in PULL_FAILURE_REASONS or terminated_reason in PULL_FAILURE_REASONS:
        reason = waiting_reason or terminated_reason
        return {"state": "failed", "message": message or reason}
    if waiting_reason in POST_PULL_REASONS or terminated_reason in POST_PULL_REASONS or pod.get("exitCode") == 127:
        return {"state": "succeeded", "message": ""}
    if pod.get("phase") == "Failed":
        reason = waiting_reason or terminated_reason or str(pod.get("podReason") or "")
        return {"state": "failed", "message": message or reason or "拉取未完成"}
    return {"state": "pulling", "message": ""}


def _catalog_image(image_id: str, payload: dict[str, Any] | None = None) -> dict[str, Any]:
    item = get_image(image_id)
    if item is None:
        raise ImagePreheatError(404, "IMAGE_NOT_FOUND", "镜像不在目录中")
    if (
        payload is not None
        and payload.get("role") == "tenant"
        and item.get("listed", True) is False
    ):
        owner = str(item.get("ownerTenant") or "").strip()
        tenant = str(payload.get("tenant") or "").strip()
        if owner and owner != tenant:
            raise ImagePreheatError(403, "FORBIDDEN", "无权预热其他租户的私有快照镜像")
    return item


def _node_names(body: dict[str, Any]) -> list[str]:
    raw = body.get("nodeNames")
    if not isinstance(raw, list):
        raise ImagePreheatError(400, "NODES_REQUIRED", "请选择节点")
    names: list[str] = []
    seen: set[str] = set()
    for item in raw:
        name = str(item).strip()
        if not name or name in seen:
            continue
        seen.add(name)
        names.append(name)
    if not names:
        raise ImagePreheatError(400, "NODES_REQUIRED", "请选择节点")
    return names


class ImagePreheatService:
    def __init__(
        self,
        settings: Settings,
        client: PreheatClient,
        history: PreheatHistoryStore | None = None,
    ) -> None:
        self._settings = settings
        self._client = client
        self._history = history if history is not None else PostgresPreheatHistory()

    def list_nodes(self, payload: dict[str, Any], image_id: str, requested_tenant: str | None) -> dict[str, Any]:
        _catalog_image(image_id, payload)
        tenant, namespace = resolve_preheat_tenant(payload, self._settings.tenants_toml_path, requested_tenant)
        allow_tainted = payload.get("role") == "admin"
        nodes = schedulable_nodes(self._client.list_nodes(), allow_tainted=allow_tainted)
        return {
            "tenant": tenant,
            "namespace": namespace,
            "nodes": [item for item in (_public_node(node) for node in nodes) if item],
        }

    def start(self, payload: dict[str, Any], image_id: str, body: dict[str, Any]) -> dict[str, Any]:
        tenant, namespace = resolve_preheat_tenant(
            payload,
            self._settings.tenants_toml_path,
            body.get("tenant") if isinstance(body.get("tenant"), str) else None,
        )
        image = _catalog_image(image_id, payload)
        node_names = _node_names(body)
        if len(node_names) > MAX_PREHEAT_NODES:
            raise ImagePreheatError(
                400,
                "TOO_MANY_NODES",
                f"单次最多预热 {MAX_PREHEAT_NODES} 个节点",
            )
        allow_tainted = payload.get("role") == "admin"
        allowed = {
            str(node.get("name"))
            for node in schedulable_nodes(self._client.list_nodes(), allow_tainted=allow_tainted)
        }
        rejected = [name for name in node_names if name not in allowed]
        if rejected:
            raise ImagePreheatError(400, "NODE_NOT_SCHEDULABLE", f"节点不可调度: {', '.join(rejected)}")
        existing_pods = self._client.list_pods(namespace, f"{PREHEAT_LABEL}=true")
        active_pods = 0
        for pod in existing_pods:
            state = interpret_pod(pod)["state"]
            if state in _TERMINAL:
                if not self._history.available():
                    self._delete_pod(namespace, str(pod.get("name") or ""))
                continue
            active_pods += 1
        if active_pods + len(node_names) > MAX_PREHEAT_NODES:
            raise ImagePreheatError(
                429,
                "TOO_MANY_ACTIVE_PREHEATS",
                f"当前并发预热任务过多，单租户最多同时运行 {MAX_PREHEAT_NODES} 个预热 Pod",
            )
        secrets = self._client.service_account_pull_secrets(namespace)
        preheat_id = str(uuid.uuid4())
        pause_image = self._settings.bff_preheat_pause_image or PAUSE_IMAGE
        created: list[str] = []
        try:
            for node_name in node_names:
                pod = build_preheat_pod(
                    preheat_id=preheat_id,
                    image_id=image_id,
                    image_uri=str(image["imageUri"]),
                    node_name=node_name,
                    namespace=namespace,
                    pull_secrets=secrets,
                    pause_image=pause_image,
                )
                self._client.create_pod(namespace, pod)
                created.append(pod["metadata"]["name"])
        except ImagePreheatError:
            self._rollback(namespace, created)
            raise
        except Exception as exc:
            self._rollback(namespace, created)
            raise ImagePreheatError(502, "PREHEAT_FAILED", "创建预热 Pod 失败") from exc
        nodes = [
            {
                "nodeName": node_name,
                "podName": pod_name(preheat_id, node_name),
                "state": "pulling",
                "message": "",
            }
            for node_name in node_names
        ]
        if self._history.available():
            try:
                self._history.insert_nodes(
                    [
                        {
                            "id": str(uuid.uuid4()),
                            "preheatId": preheat_id,
                            "imageId": image_id,
                            "imageUri": image["imageUri"],
                            "tenant": tenant,
                            "namespace": namespace,
                            "nodeName": node["nodeName"],
                            "podName": node["podName"],
                            "state": "pulling",
                            "message": "",
                            "createdBy": actor_label(payload),
                        }
                        for node in nodes
                    ]
                )
            except Exception as exc:
                self._rollback(namespace, created)
                raise ImagePreheatError(502, "PREHEAT_HISTORY_FAILED", "预热已取消：写历史失败") from exc
        return {
            "preheatId": preheat_id,
            "tenant": tenant,
            "namespace": namespace,
            "imageUri": image["imageUri"],
            "nodes": nodes,
        }

    def list_history(self, payload: dict[str, Any], image_id: str) -> dict[str, Any]:
        _catalog_image(image_id)
        if not self._history.available():
            return {"persisted": False, "items": []}
        tenant_filter = str(payload.get("tenant") or "") if payload.get("role") == "tenant" else None
        self._reconcile(self._history.list_for_image(image_id, tenant_filter or None))
        return {"persisted": True, "items": self._history.list_for_image(image_id, tenant_filter or None)}

    def _reconcile(self, rows: list[dict[str, Any]]) -> None:
        grouped: dict[str, list[dict[str, Any]]] = {}
        for row in rows:
            if row.get("state") not in _TERMINAL | {"pulling"}:
                continue
            namespace = str(row.get("namespace") or "")
            if not namespace:
                continue
            grouped.setdefault(namespace, []).append(row)
        for namespace, group in grouped.items():
            try:
                pods = self._client.list_pods(namespace, f"{PREHEAT_LABEL}=true")
            except Exception:
                continue
            by_name = {str(pod.get("name") or ""): pod for pod in pods}
            for row in group:
                self._reconcile_row(namespace, row, by_name)

    def _reconcile_row(self, namespace: str, row: dict[str, Any], pods: dict[str, dict[str, Any]]) -> None:
        pod_name_value = str(row.get("podName") or "")
        pod = pods.get(pod_name_value)
        if row.get("state") == "pulling":
            row_id = str(row.get("id") or "")
            if pod is None:
                self._history.mark(row_id, "failed", "没有找到预热 Pod")
                return
            interpreted = interpret_pod(pod)
            if interpreted["state"] not in _TERMINAL:
                return
            if self._history.mark(row_id, interpreted["state"], interpreted["message"]):
                self._delete_pod(namespace, pod_name_value)
            return
        if pod is None:
            return
        if interpret_pod(pod)["state"] in _TERMINAL:
            self._delete_pod(namespace, pod_name_value)

    def get(self, payload: dict[str, Any], preheat_id: str, requested_tenant: str | None) -> dict[str, Any]:
        try:
            uuid.UUID(preheat_id)
        except ValueError as exc:
            raise ImagePreheatError(400, "INVALID_PREHEAT", "预热任务编号无效") from exc
        tenant, namespace = resolve_preheat_tenant(payload, self._settings.tenants_toml_path, requested_tenant)
        pods = self._client.list_pods(namespace, f"{PREHEAT_ID_LABEL}={preheat_id}")
        nodes: list[dict[str, str]] = []
        for pod in pods:
            interpreted = interpret_pod(pod)
            name = str(pod.get("name") or "")
            nodes.append(
                {
                    "nodeName": str(pod.get("nodeName") or ""),
                    "podName": name,
                    "state": interpreted["state"],
                    "message": interpreted["message"],
                }
            )
        return {"preheatId": preheat_id, "tenant": tenant, "namespace": namespace, "nodes": nodes}

    def _delete_pod(self, namespace: str, name: str) -> None:
        if not name:
            return
        try:
            self._client.delete_pod(namespace, name)
        except Exception:
            return

    def _rollback(self, namespace: str, names: list[str]) -> None:
        for name in names:
            try:
                self._client.delete_pod(namespace, name)
            except Exception:
                continue
