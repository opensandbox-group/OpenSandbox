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

"""
Kubernetes diagnostics mixins for the Diagnostics API.

K8sDiagnosticsMixin serves sandbox logs and events from K8s Pod state;
K8sStartupDiagnosticsMixin explains Pods that never became ready. Both
are mixed into KubernetesSandboxService.
"""

from __future__ import annotations

import logging
import threading
import time
from typing import TYPE_CHECKING, Any

from fastapi import HTTPException, status
from kubernetes.client.exceptions import ApiException

from opensandbox_server.services.constants import (
    SANDBOX_ID_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.diagnostics import (
    DiagnosticContext,
    DiagnosticResult,
    limit_diagnostic_lines,
    unsupported_scope_error,
)
from opensandbox_server.services.k8s.workload_access import _get_owned_workload_or_404
from opensandbox_server.services.k8s.error_helpers import _build_k8s_api_error
from opensandbox_server.services.k8s.status_helpers import IMAGE_PULL_CONDITION_REASONS
from opensandbox_server.services.k8s.workload_mapper import _build_sandbox_from_workload

if TYPE_CHECKING:
    from opensandbox_server.services.k8s.client import K8sClient
    from opensandbox_server.services.k8s.workload_provider import WorkloadProvider


def _allocated_pods_from_provider(workload_provider: Any, workload: Any) -> list[str]:
    """Ask the workload provider for pool-allocated pod names when unlabelled."""
    if workload is None or workload_provider is None:
        return []
    getter = getattr(workload_provider, "get_allocated_pod_names", None)
    if not callable(getter):
        return []
    names = getter(workload)
    if not isinstance(names, (list, tuple)):
        return []
    return [name for name in names if isinstance(name, str) and name]

_SUPPORTED_LOG_SCOPES = ("container", "all")
logger = logging.getLogger(__name__)
_SUPPORTED_EVENT_SCOPES = ("runtime", "all")
_STABLE_LOG_LINE_LIMIT = 100
_STABLE_EVENT_LINE_LIMIT = 50

#: Default container to pull logs from when the caller does not specify one.
#: OSB-managed sandbox pods canonically run the user workload in a container
#: named "sandbox" alongside sidecars (e.g. "egress") and init containers
#: (e.g. "execd-installer"). Without this default, Kubernetes returns HTTP 400
#: on any pod with more than one container.
DEFAULT_LOG_CONTAINER = "sandbox"


class K8sDiagnosticsMixin:
    """Mixin that implements diagnostics methods for the Kubernetes backend."""

    if TYPE_CHECKING:
        k8s_client: K8sClient
        workload_provider: WorkloadProvider

        def _resolve_namespace(self) -> str: ...
        def _resolve_namespace_for_lookup(self, sandbox_id: str) -> str: ...

    def get_sandbox_diagnostic_context(self, sandbox_id: str) -> DiagnosticContext:
        try:
            namespace = self._resolve_namespace_for_lookup(sandbox_id)
            workload = _get_owned_workload_or_404(self.workload_provider, namespace, sandbox_id)
            sandbox = _build_sandbox_from_workload(workload, self.workload_provider)
        except HTTPException:
            raise
        except Exception as exc:
            logger.exception(f"Error getting sandbox diagnostic context {sandbox_id}")
            raise _build_k8s_api_error("get sandbox diagnostic context", exc) from exc
        metadata = workload.get("metadata", {}) if isinstance(workload, dict) else workload.metadata
        name = metadata.get("name") if isinstance(metadata, dict) else metadata.name
        uid = metadata.get("uid") if isinstance(metadata, dict) else metadata.uid
        identifiers = {"namespace": namespace}
        if name:
            identifiers["workloadName"] = name
        if uid:
            identifiers["workloadUid"] = str(uid)
        pod_names = _allocated_pods_from_provider(
            getattr(self, "workload_provider", None), workload
        )
        if len(pod_names) == 1:
            identifiers["podName"] = pod_names[0]
        return DiagnosticContext(
            sandbox_id=sandbox_id,
            state=sandbox.status.state,
            backend_type="kubernetes",
            backend_identifiers=identifiers,
        )

    def get_sandbox_log_diagnostics(
        self,
        sandbox_id: str,
        scope: str,
    ) -> DiagnosticResult:
        """Collect stable log diagnostics using Kubernetes capabilities."""
        normalized_scope = scope.strip().lower()
        if normalized_scope not in _SUPPORTED_LOG_SCOPES:
            raise unsupported_scope_error("logs", scope, _SUPPORTED_LOG_SCOPES)

        content = self.get_sandbox_logs(
            sandbox_id,
            tail=_STABLE_LOG_LINE_LIMIT + 1,
        )
        content, truncated = limit_diagnostic_lines(
            content,
            _STABLE_LOG_LINE_LIMIT,
            keep_tail=True,
        )
        warnings: tuple[str, ...] = ()
        if normalized_scope == "all":
            warnings = (
                "The current backend only contributes sandbox container logs to the all scope.",
            )
        return DiagnosticResult(
            sandbox_id=sandbox_id,
            kind="logs",
            scope=normalized_scope,
            content=content,
            truncated=truncated,
            warnings=warnings,
        )

    def get_sandbox_event_diagnostics(
        self,
        sandbox_id: str,
        scope: str,
    ) -> DiagnosticResult:
        """Collect stable event diagnostics using Kubernetes capabilities."""
        normalized_scope = scope.strip().lower()
        if normalized_scope not in _SUPPORTED_EVENT_SCOPES:
            raise unsupported_scope_error("events", scope, _SUPPORTED_EVENT_SCOPES)

        content = self.get_sandbox_events(
            sandbox_id,
            limit=_STABLE_EVENT_LINE_LIMIT + 1,
        )
        content, truncated = limit_diagnostic_lines(
            content,
            _STABLE_EVENT_LINE_LIMIT,
            keep_tail=False,
        )
        warnings: tuple[str, ...] = ()
        if normalized_scope == "all":
            warnings = ("The current backend only contributes runtime events to the all scope.",)
        return DiagnosticResult(
            sandbox_id=sandbox_id,
            kind="events",
            scope=normalized_scope,
            content=content,
            truncated=truncated,
            warnings=warnings,
        )

    def _find_pod_for_sandbox(self, sandbox_id: str):
        resolve_lookup_ns = getattr(self, "_resolve_namespace_for_lookup", None)
        namespace = (
            str(resolve_lookup_ns(sandbox_id))
            if callable(resolve_lookup_ns)
            else self._resolve_namespace()
        )
        workload = None
        workload_provider = getattr(self, "workload_provider", None)
        if workload_provider is not None:
            workload = _get_owned_workload_or_404(
                workload_provider,
                namespace,
                sandbox_id,
            )
        label_selector = f"{SANDBOX_ID_LABEL}={sandbox_id}"
        try:
            pods = self.k8s_client.list_pods(
                namespace=namespace,
                label_selector=label_selector,
            )
            if not pods:
                # Pool-allocated pods don't carry the sandbox ID label.
                pods = [
                    pod
                    for name in _allocated_pods_from_provider(workload_provider, workload)
                    if (pod := self.k8s_client.read_pod(namespace, name)) is not None
                ]
        except Exception as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_API_ERROR,
                    "message": f"Failed to query pods for sandbox {sandbox_id}: {exc}",
                },
            ) from exc

        if not pods:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND,
                    "message": f"No pod found for sandbox '{sandbox_id}'",
                },
            )
        return pods[0]

    def get_sandbox_logs(
        self,
        sandbox_id: str,
        tail: int = 100,
    ) -> str:
        pod = self._find_pod_for_sandbox(sandbox_id)
        pod_name = pod.metadata.name
        core_v1 = self.k8s_client.get_core_v1_api()

        target_container = self._resolve_log_container(pod)

        kwargs: dict = {
            "name": pod_name,
            "namespace": pod.metadata.namespace,
            "container": target_container,
            "tail_lines": tail,
            "timestamps": True,
        }

        try:
            log_text = core_v1.read_namespaced_pod_log(**kwargs)
        except ApiException as exc:
            raise _map_pod_log_error(pod_name, target_container, exc) from exc

        return log_text or "(no logs)"

    @staticmethod
    def _resolve_log_container(pod) -> str:
        """Pick the container to read logs from.

        Order of preference:
        1. ``DEFAULT_LOG_CONTAINER`` ("sandbox") when present.
        2. The first regular container declared in the pod spec.
        3. The first init container.
        """
        spec = getattr(pod, "spec", None)
        regular = list(getattr(spec, "containers", None) or []) if spec else []
        init = list(getattr(spec, "init_containers", None) or []) if spec else []
        all_names = [c.name for c in regular] + [c.name for c in init]

        if DEFAULT_LOG_CONTAINER in all_names:
            return DEFAULT_LOG_CONTAINER
        if regular:
            return regular[0].name
        if init:
            return init[0].name
        # Fall back to the canonical name so the upstream Kubernetes error is
        # explicit instead of silently None-ing the container kwarg.
        return DEFAULT_LOG_CONTAINER

    def get_sandbox_events(self, sandbox_id: str, limit: int = 50) -> str:
        pod = self._find_pod_for_sandbox(sandbox_id)
        pod_name = pod.metadata.name
        core_v1 = self.k8s_client.get_core_v1_api()

        events: list[Any] = []
        continuation: str | None = None
        try:
            while len(events) < limit:
                if continuation is None:
                    events_resp = core_v1.list_namespaced_event(
                        namespace=pod.metadata.namespace,
                        field_selector=f"involvedObject.name={pod_name}",
                        limit=limit,
                    )
                else:
                    events_resp = core_v1.list_namespaced_event(
                        namespace=pod.metadata.namespace,
                        field_selector=f"involvedObject.name={pod_name}",
                        limit=limit,
                        _continue=continuation,
                    )

                events.extend(events_resp.items or [])
                metadata = getattr(events_resp, "metadata", None)
                next_continuation = getattr(metadata, "_continue", None)
                if not next_continuation or next_continuation == continuation:
                    break
                continuation = next_continuation
        except ApiException as exc:
            raise _map_pod_event_error(pod_name, exc) from exc

        if not events:
            return "(no events)"

        lines: list[str] = []
        for ev in events[:limit]:
            ts = ev.last_timestamp or ev.event_time or ev.first_timestamp or "N/A"
            lines.append(
                f"[{ts}] {ev.type:8s} {ev.reason or 'N/A':20s} {ev.message or ''}"
            )
        return "\n".join(lines)


_STARTUP_DETAIL_MAX_PODS = 3
_STARTUP_DETAIL_MAX_EVENTS = 5
_STARTUP_DETAIL_MAX_ITEM_CHARS = 300
_STARTUP_DETAIL_MAX_CHARS = 1500


def _clip(text: Any, limit: int = _STARTUP_DETAIL_MAX_ITEM_CHARS) -> str:
    value = " ".join(str(text).split())
    return value if len(value) <= limit else value[: limit - 3] + "..."


# A termination message can contain log output (FallbackToLogsOnError).
# Event and waiting messages can include probe output, URLs and Secret data.
_STARTUP_REASONS = {
    "BackOff",
    "Completed",
    "ContainerCannotRun",
    "ContainerCreating",
    "ContainerStatusUnknown",
    "CrashLoopBackOff",
    "CreateContainerConfigError",
    "CreateContainerError",
    "DeadlineExceeded",
    "ErrImageNeverPull",
    "ErrImagePull",
    "Error",
    "Evicted",
    "Failed",
    "FailedAttachVolume",
    "FailedCreate",
    "FailedCreatePodSandBox",
    "FailedMount",
    "FailedScheduling",
    "FailedToRetrieveImagePullSecret",
    "ImagePullBackOff",
    "InvalidImageName",
    "NodeLost",
    "OOMKilled",
    "OutOfcpu",
    "OutOfmemory",
    "PodInitializing",
    "RunContainerError",
    "StartError",
    "Unhealthy",
    "Unschedulable",
}
_STARTUP_READ_SLOTS = threading.BoundedSemaphore(4)


def _request_timeout(deadline: float) -> tuple[float, float]:
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError
    # The Python Kubernetes client ignores a single float timeout.
    return min(0.5, remaining / 2), min(1.0, remaining / 2)


def _pod_status_details(pod: Any) -> list[str]:
    """Summarize structured Pod state without forwarding free-form messages."""
    details: list[str] = []
    pod_status = getattr(pod, "status", None)
    if pod_status is None:
        return details
    containers = getattr(pod_status, "container_statuses", None) or []
    main_running = any(
        cs.name == DEFAULT_LOG_CONTAINER and getattr(cs.state, "running", None) for cs in containers
    )
    # Native sidecars remain part of Pod readiness after ordinary init has finished.
    init_sidecars = {
        container.name
        for container in getattr(getattr(pod, "spec", None), "init_containers", None) or []
        if getattr(container, "restart_policy", None) == "Always"
    }
    for kind, statuses in (
        ("container", sorted(containers, key=lambda cs: cs.name != DEFAULT_LOG_CONTAINER)),
        ("init container", getattr(pod_status, "init_container_statuses", None)),
    ):
        for cs in statuses or []:
            if kind == "init container" and main_running and cs.name not in init_sidecars:
                continue
            waiting = getattr(cs.state, "waiting", None)
            terminated = getattr(cs.state, "terminated", None)
            action = "terminated"
            if waiting is not None:
                if waiting.reason in _STARTUP_REASONS:
                    details.append(f"{kind} {cs.name} waiting: {waiting.reason}")
                # A running container may already have recovered from a previous exit.
                if getattr(cs, "restart_count", 0):
                    terminated = getattr(getattr(cs, "last_state", None), "terminated", None)
                    action = "previously terminated"
            if terminated is None or not isinstance(terminated.exit_code, int):
                continue
            if not terminated.exit_code and kind == "init container":
                continue
            reason = terminated.reason if terminated.reason in _STARTUP_REASONS else "Unknown"
            result = f"exit={terminated.exit_code}"
            if isinstance(getattr(terminated, "signal", None), int) and terminated.signal:
                result += f", signal={terminated.signal}"
            details.append(f"{kind} {cs.name} {action} ({result}): {reason}")

    for cond in getattr(pod_status, "conditions", None) or []:
        if cond.type == "PodScheduled" and cond.status == "False":
            reason = cond.reason if cond.reason in _STARTUP_REASONS else "Unknown"
            resource = next(
                (
                    r
                    for r in ("cpu", "memory", "ephemeral-storage")
                    if f"Insufficient {r}" in (cond.message or "")
                ),
                None,
            )
            suffix = f" (Insufficient {resource})" if resource else ""
            details.append(f"not scheduled: {reason}{suffix}")
    if getattr(pod_status, "reason", None) in _STARTUP_REASONS:
        details.append(f"pod reason: {pod_status.reason}")
    return details


def _image_pull_reason(workload: dict[str, Any]) -> str | None:
    # A Pending controller condition can survive a Pod replacement.
    for cond in (workload.get("status") or {}).get("conditions") or []:
        if (
            cond.get("type") == "Progressing"
            and cond.get("status") == "True"
            and cond.get("reason") in IMAGE_PULL_CONDITION_REASONS
        ):
            return cond["reason"]
    return None


def _warning_summary(event: Any) -> str | None:
    if event.reason not in _STARTUP_REASONS:
        return None
    text = f"event {event.reason}"
    message = event.message or ""
    if event.reason == "Unhealthy":
        for probe in ("Startup", "Readiness", "Liveness"):
            if message.startswith(f"{probe} probe failed"):
                return f"{text} ({probe} probe failed)"
    if event.reason == "FailedCreate" and "exceeded quota" in message.lower():
        return f"{text} (exceeded quota)"
    if event.reason == "Failed" and message.startswith("Failed to pull image"):
        return f"{text} (Failed to pull image)"
    return text


class K8sStartupDiagnosticsMixin:
    """Best-effort details for sandboxes that did not become ready."""

    k8s_client: "K8sClient"

    def _warning_events_for(
        self, namespace: str, name: str, uid: str, deadline: float
    ) -> list[str]:
        try:
            timeout = _request_timeout(deadline)
            resp = self.k8s_client.get_core_v1_api(retry=False).list_namespaced_event(
                namespace=namespace,
                field_selector=f"involvedObject.name={name},involvedObject.uid={uid},type=Warning",
                limit=50,
                _request_timeout=timeout,
            )
            events = list(resp.items or [])
        except Exception:
            # Missing events permission must not discard a known exit code.
            return []
        events.sort(
            key=lambda ev: str(
                getattr(ev, "last_timestamp", None)
                or getattr(ev, "event_time", None)
                or getattr(ev, "first_timestamp", None)
                or ""
            ),
            reverse=True,
        )
        lines: list[str] = []
        for ev in events:
            ref = getattr(ev, "involved_object", None)
            if not ref or (ref.namespace, ref.name, ref.uid) != (namespace, name, uid):
                continue
            line = _warning_summary(ev)
            if line and line not in lines:
                lines.append(line)
                if len(lines) >= _STARTUP_DETAIL_MAX_EVENTS:
                    break
        return lines

    def collect_startup_failure_details(
        self,
        sandbox_id: str,
        namespace: str,
        workload: dict[str, Any],
        deadline: float,
        *,
        include_empty: bool = True,
    ) -> str:
        """Read only Pods controlled by this instance of the workload."""
        # Keep the slot until the blocking call finishes even if asyncio timed out.
        if not _STARTUP_READ_SLOTS.acquire(blocking=False):
            return ""
        try:
            metadata = workload["metadata"]
            name, uid = metadata["name"], metadata["uid"]
            pods = self.k8s_client.list_pods(
                namespace=namespace,
                label_selector=f"{SANDBOX_ID_LABEL}={sandbox_id}",
                limit=_STARTUP_DETAIL_MAX_PODS,
                request_timeout=_request_timeout(deadline),
            )
            parts: list[str] = []
            if not pods:
                if include_empty:
                    parts.append("no pod found for sandbox")
                if pull_reason := _image_pull_reason(workload):
                    parts.append(f"workload {name}: {pull_reason}")
            has_eligible_pod = False
            for pod in pods[:_STARTUP_DETAIL_MAX_PODS]:
                md = pod.metadata
                if (
                    md.namespace != namespace
                    or not md.uid
                    or getattr(md, "deletion_timestamp", None)
                    or not any(
                        ref.controller and ref.name == name and ref.uid == uid
                        for ref in md.owner_references or []
                    )
                ):
                    continue
                has_eligible_pod = True
                details = _pod_status_details(pod)
                details.extend(self._warning_events_for(namespace, md.name, md.uid, deadline))
                if details:
                    parts.append(f"pod {md.name}: " + "; ".join(map(_clip, details)))
                elif include_empty:
                    parts.append(f"pod {md.name}: no failure reason reported")
            if not has_eligible_pod:
                events = self._warning_events_for(namespace, name, uid, deadline)
                if events:
                    parts.append(f"workload {name}: " + "; ".join(events))
            return _clip(" | ".join(parts), _STARTUP_DETAIL_MAX_CHARS)
        finally:
            _STARTUP_READ_SLOTS.release()


def _map_pod_log_error(pod_name: str, container: str, exc: ApiException) -> HTTPException:
    """Translate a Kubernetes pod-log ApiException into a sensible HTTPException.

    Bare ``ApiException`` instances are not JSON-serialisable, so when they
    escape the request handler FastAPI/uvicorn surfaces them as opaque 500
    responses. Wrap them with structured detail and a status code that
    reflects whether the problem is the request, the credentials, or the
    cluster itself.
    """
    raw_status = getattr(exc, "status", None) or 0
    body = getattr(exc, "body", None) or str(exc)

    if raw_status == 400:
        return HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.K8S_API_ERROR,
                "message": (
                    f"Kubernetes rejected log request for pod '{pod_name}' "
                    f"container '{container}': {body}"
                ),
            },
        )
    if raw_status in (401, 403):
        return HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail={
                "code": SandboxErrorCodes.K8S_API_ERROR,
                "message": (
                    f"Kubernetes denied log access for pod '{pod_name}' "
                    f"container '{container}': {body}"
                ),
            },
        )
    if raw_status == 404:
        return HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail={
                "code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND,
                "message": (
                    f"Pod '{pod_name}' or container '{container}' not found: {body}"
                ),
            },
        )
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail={
            "code": SandboxErrorCodes.K8S_API_ERROR,
            "message": (
                f"Kubernetes returned {raw_status} when reading logs for pod "
                f"'{pod_name}' container '{container}': {body}"
            ),
        },
    )


def _map_pod_event_error(pod_name: str, exc: ApiException) -> HTTPException:
    """Translate a Kubernetes event ApiException into a contract error."""
    raw_status = getattr(exc, "status", None) or 0
    body = getattr(exc, "body", None) or str(exc)

    if raw_status == 400:
        return HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.K8S_API_ERROR,
                "message": (
                    f"Kubernetes rejected event request for pod '{pod_name}': {body}"
                ),
            },
        )
    if raw_status in (401, 403):
        return HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail={
                "code": SandboxErrorCodes.K8S_API_ERROR,
                "message": f"Kubernetes denied event access for pod '{pod_name}': {body}",
            },
        )
    if raw_status == 404:
        return HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail={
                "code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND,
                "message": f"Pod '{pod_name}' not found when reading events: {body}",
            },
        )
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail={
            "code": SandboxErrorCodes.K8S_API_ERROR,
            "message": (
                f"Kubernetes returned {raw_status} when reading events for pod "
                f"'{pod_name}': {body}"
            ),
        },
    )
