# Copyright 2026 Alibaba Group Holding Ltd.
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

import logging
import time
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional

import grpc.aio
from google.protobuf import timestamp_pb2

from opensandbox_server.api.schema import Endpoint, ImageSpec, NetworkPolicy, PlatformSpec, Volume
from opensandbox_server.config import EGRESS_MODE_DNS, INGRESS_MODE_GATEWAY
from opensandbox_server.services.constants import SANDBOX_ID_LABEL
from opensandbox_server.services.helpers import format_ingress_endpoint
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.flux import fluxsandbox_pb2, fluxsandbox_pb2_grpc
from opensandbox_server.services.k8s.workload_provider import WorkloadProvider

logger = logging.getLogger(__name__)

# flux-sandbox CRD coordinates (used by update_expiration via the K8s client).
_FLUX_GROUP = "sandbox.flux.io"
_FLUX_VERSION = "v1alpha1"
_FLUX_PLURAL = "sandboxes"


class FluxSandboxProvider(WorkloadProvider):
    """WorkloadProvider backed by the flux-sandbox controller gRPC service."""

    def __init__(
        self,
        k8s_client: K8sClient,
        app_config: Optional[Any] = None,
    ):
        # Retain k8s_client for update_expiration (direct CR patch of expireTime).
        self.k8s_client = k8s_client
        self.ingress_config = getattr(app_config, "ingress", None) if app_config else None

        cfg = getattr(app_config, "flux_sandbox", None) if app_config else None
        if cfg is None:
            raise ValueError(
                "flux_sandbox configuration block is required for FluxSandboxProvider."
            )
        self.flux_config = cfg
        self.timeout_seconds = cfg.timeout_seconds

        # Defer channel creation to first use — grpc.aio channels bind to the
        # event loop that creates them. __init__ may run on a different loop
        # than the uvicorn request loop, causing "attached to a different loop"
        # errors. The _ensure_channel method creates the channel lazily inside
        # the running event loop.
        self._channel = None
        self._stub = None
        self._sync_channel = None
        self._sync_stub = None
        # Metadata for optional bearer-token auth.
        self._metadata = ()
        if cfg.auth_token:
            self._metadata = (("authorization", f"Bearer {cfg.auth_token}"),)
        logger.info(
            "FluxSandboxProvider initialized: endpoint=%s, timeout=%ss, tls=%s",
            cfg.endpoint, self.timeout_seconds, cfg.use_tls,
        )

    # ------------------------------------------------------------------
    # gRPC call helper
    # ------------------------------------------------------------------
    def _ensure_channel(self):
        """Lazily create the gRPC channel and stub on first use.

        grpc.aio channels bind to the event loop that creates them. Since
        __init__ may run on a different loop than the uvicorn request loop,
        we defer creation to the first async call.
        """
        if self._stub is None:
            cfg = self.flux_config
            if cfg.use_tls:
                credentials = grpc.aio.ssl_channel_credentials()
                self._channel = grpc.aio.secure_channel(cfg.endpoint, credentials)
            else:
                self._channel = grpc.aio.insecure_channel(cfg.endpoint)
            self._stub = fluxsandbox_pb2_grpc.SandboxProviderServiceStub(self._channel)
            logger.info(
                "FluxSandboxProvider gRPC channel created (lazy): endpoint=%s, tls=%s",
                cfg.endpoint, cfg.use_tls,
            )

    def _ensure_sync_channel(self):
        """Lazily create a synchronous gRPC channel for use in ThreadPoolExecutor."""
        if self._sync_stub is None:
            cfg = self.flux_config
            if cfg.use_tls:
                self._sync_channel = grpc.secure_channel(cfg.endpoint, grpc.ssl_channel_credentials())
            else:
                self._sync_channel = grpc.insecure_channel(cfg.endpoint)
            self._sync_stub = fluxsandbox_pb2_grpc.SandboxProviderServiceStub(self._sync_channel)
            logger.info(
                "FluxSandboxProvider sync gRPC channel created: endpoint=%s, tls=%s",
                cfg.endpoint, cfg.use_tls,
            )

    async def _call(self, method_name, request):
        """Invoke an async gRPC method with the configured timeout and auth metadata."""
        self._ensure_channel()
        method = getattr(self._stub, method_name)
        return await method(
            request,
            timeout=self.timeout_seconds,
            metadata=self._metadata,
        )

    def _call_sync(self, method_name, request):
        """Invoke a synchronous gRPC method with the configured timeout and auth metadata."""
        self._ensure_sync_channel()
        method = getattr(self._sync_stub, method_name)
        return method(
            request,
            timeout=self.timeout_seconds,
            metadata=self._metadata,
        )

    # ------------------------------------------------------------------
    # create_workload
    # ------------------------------------------------------------------
    async def create_workload(
        self,
        sandbox_id: str,
        namespace: str,
        image_spec: ImageSpec,
        entrypoint: List[str],
        env: Dict[str, str],
        resource_limits: Dict[str, str],
        labels: Dict[str, str],
        expires_at: Optional[datetime],
        execd_image: str,
        extensions: Optional[Dict[str, str]] = None,
        network_policy: Optional[NetworkPolicy] = None,
        egress_image: Optional[str] = None,
        volumes: Optional[List[Volume]] = None,
        platform: Optional[PlatformSpec] = None,
        annotations: Optional[Dict[str, str]] = None,
        egress_auth_token: Optional[str] = None,
        egress_mode: str = EGRESS_MODE_DNS,
        credential_proxy_enabled: bool = False,
        resource_requests: Optional[Dict[str, str]] = None,
        egress_env: Optional[Dict[str, Optional[str]]] = None,
    ) -> Dict[str, Any]:
        # sandboxGroup is a per-request parameter that tells the flux controller
        # which SandboxGroup pool to route to. It must be provided by the caller
        # in extensions["sandboxGroup"] — there is no server-level default.
        exts = dict(extensions or {})
        if not exts.get("sandboxGroup"):
            raise ValueError(
                "extensions['sandboxGroup'] is required for flux-sandbox runtime. "
                "Pass it in the create request: extensions={'sandboxGroup': '...'}."
            )

        # Build the proto request.
        req = fluxsandbox_pb2.CreateSandboxRequest(
            sandbox_id=sandbox_id,
            namespace=namespace or "",
            entrypoint=list(entrypoint or []),
            env=dict(env or {}),
            resource_limits=dict(resource_limits or {}),
            labels=dict(labels or {}),
            execd_image=execd_image or "",
            extensions=exts,
            annotations=dict(annotations or {}),
            egress_mode=egress_mode or "",
        )
        if image_spec is not None and image_spec.uri:
            req.image_spec.uri = image_spec.uri
            if image_spec.auth is not None:
                req.image_spec.auth.username = image_spec.auth.username or ""
                req.image_spec.auth.password = image_spec.auth.password or ""
        if expires_at is not None:
            req.expires_at.FromDatetime(expires_at)
        if platform is not None:
            req.platform.os = platform.os or ""
            req.platform.arch = platform.arch or ""

        try:
            t_grpc_call = time.perf_counter()
            resp = await self._call("CreateSandbox", req)
            t_grpc_done = time.perf_counter()
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.INVALID_ARGUMENT:
                raise ValueError(f"flux create_sandbox rejected: {e.details()}") from e
            raise RuntimeError(f"flux create_sandbox failed: {e.details()}") from e

        # gRPC 纯调用耗时 = controller + scheduler + agent 整个后端链路
        # （不含 to_thread 调度开销，也不含 proto 构建和响应解析）
        logger.info(
            "FluxSandboxProvider.create_workload: sandbox_id=%s phase=%s endpoint=%s grpc_call=%.2fms",
            resp.sandbox_id, resp.phase, resp.agent_pod_endpoint,
            (t_grpc_done - t_grpc_call) * 1000,
        )
        # Return the fields the caller (FluxSandboxService.create_sandbox) needs
        # to assemble a response without an extra get_workload round-trip.
        # uid/apiVersion/kind are only needed by KubernetesSandboxService for
        # PVC ownerReference patching, which flux runtime does not use.
        return {
            "name": resp.sandbox_id or sandbox_id,
            "phase": resp.phase,
            "message": resp.message,
        }

    # ------------------------------------------------------------------
    # get_workload
    # ------------------------------------------------------------------
    async def get_workload(self, sandbox_id: str, namespace: str) -> Optional[Any]:
        req = fluxsandbox_pb2.GetSandboxRequest(
            sandbox_id=sandbox_id,
            namespace=namespace or "",
        )
        try:
            resp = await self._call("GetSandbox", req)
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.NOT_FOUND:
                return None
            raise RuntimeError(f"flux get_sandbox failed: {e.details()}") from e

        if not resp.found or resp.sandbox is None:
            return None
        workload = _proto_sandbox_to_dict(resp.sandbox)
        # Ensure the OpenSandbox id label is present so _build_sandbox_from_workload
        # can reconstruct Sandbox.id and list_workloads selectors match.
        if sandbox_id:
            workload.setdefault("metadata", {}).setdefault("labels", {})
            if not workload["metadata"]["labels"].get(SANDBOX_ID_LABEL):
                workload["metadata"]["labels"][SANDBOX_ID_LABEL] = sandbox_id
        return workload

    def get_workload_sync(self, sandbox_id: str, namespace: str) -> Optional[Any]:
        """Synchronous version of get_workload for use in ThreadPoolExecutor."""
        req = fluxsandbox_pb2.GetSandboxRequest(
            sandbox_id=sandbox_id,
            namespace=namespace or "",
        )
        try:
            resp = self._call_sync("GetSandbox", req)
        except grpc.RpcError as e:
            if e.code() == grpc.StatusCode.NOT_FOUND:
                return None
            raise RuntimeError(f"flux get_sandbox failed: {e.details()}") from e

        if not resp.found or resp.sandbox is None:
            return None
        workload = _proto_sandbox_to_dict(resp.sandbox)
        if sandbox_id:
            workload.setdefault("metadata", {}).setdefault("labels", {})
            if not workload["metadata"]["labels"].get(SANDBOX_ID_LABEL):
                workload["metadata"]["labels"][SANDBOX_ID_LABEL] = sandbox_id
        return workload

    # ------------------------------------------------------------------
    # delete_workload
    # ------------------------------------------------------------------
    async def delete_workload(self, sandbox_id: str, namespace: str) -> None:
        req = fluxsandbox_pb2.DeleteSandboxRequest(
            sandbox_id=sandbox_id,
            namespace=namespace or "",
        )
        try:
            await self._call("DeleteSandbox", req)
        except grpc.aio.AioRpcError as e:
            # Idempotent: treat NOT_FOUND as already deleted (success).
            if e.code() == grpc.StatusCode.NOT_FOUND:
                logger.info("flux delete_sandbox: %s already gone", sandbox_id)
                return
            raise RuntimeError(f"flux delete_sandbox failed: {e.details()}") from e

    async def pause_sandbox(self, sandbox_id: str, namespace: str) -> None:
        """Pause a running sandbox via flux-sandbox gRPC PauseSandbox.

        Raises ValueError if the sandbox is not found.
        Raises RuntimeError if the gRPC call fails.
        """
        req = fluxsandbox_pb2.PauseSandboxRequest(sandbox_id=sandbox_id)
        try:
            await self._call("PauseSandbox", req)
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.NOT_FOUND:
                raise ValueError(f"Sandbox {sandbox_id} not found") from e
            raise RuntimeError(f"Pause sandbox failed: {e.details()}") from e

    async def resume_sandbox(self, sandbox_id: str, namespace: str) -> None:
        """Resume a paused sandbox via flux-sandbox gRPC ResumeSandbox.

        Raises ValueError if the sandbox is not found.
        Raises RuntimeError if the gRPC call fails.
        """
        req = fluxsandbox_pb2.ResumeSandboxRequest(sandbox_id=sandbox_id)
        try:
            await self._call("ResumeSandbox", req)
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.NOT_FOUND:
                raise ValueError(f"Sandbox {sandbox_id} not found") from e
            raise RuntimeError(f"Resume sandbox failed: {e.details()}") from e

    # ------------------------------------------------------------------
    # list_workloads
    # ------------------------------------------------------------------
    async def list_workloads(self, namespace: str, label_selector: str) -> List[Any]:
        # OpenSandbox passes a bare key like "opensandbox.io/id" (key-existence).
        # Express it as {"opensandbox.io/id": ""} in the proto map.
        selector_map: Dict[str, str] = {}
        if label_selector:
            # Support both bare-key ("k") and "k=v" / "k1=v1,k2=v2" forms.
            for part in label_selector.split(","):
                part = part.strip()
                if not part:
                    continue
                if "=" in part:
                    k, v = part.split("=", 1)
                    selector_map[k.strip()] = v.strip()
                else:
                    selector_map[part] = ""

        req = fluxsandbox_pb2.ListSandboxesRequest(
            namespace=namespace or "",
            label_selector=selector_map,
        )
        try:
            resp = await self._call("ListSandboxes", req)
        except grpc.aio.AioRpcError as e:
            raise RuntimeError(f"flux list_sandboxes failed: {e.details()}") from e

        result = []
        for sb in resp.sandboxes:
            workload = _proto_sandbox_to_dict(sb)
            # Ensure the OpenSandbox id label is present.
            sid = (workload.get("metadata", {}).get("labels", {}) or {}).get(SANDBOX_ID_LABEL)
            if sid:
                workload.setdefault("metadata", {}).setdefault("labels", {})
                workload["metadata"]["labels"].setdefault(SANDBOX_ID_LABEL, sid)
            result.append(workload)
        return result

    # ------------------------------------------------------------------
    # update_expiration (via direct K8s CR patch; flux has no renew RPC)
    # ------------------------------------------------------------------
    def update_expiration(self, sandbox_id: str, namespace: str, expires_at: datetime) -> None:
        if self.k8s_client is None:
            raise RuntimeError(
                "FluxSandboxProvider cannot update expiration without a k8s_client."
            )
        body = {"spec": {"expireTime": expires_at.astimezone(timezone.utc).isoformat()}}
        try:
            self.k8s_client.patch_custom_object(
                group=_FLUX_GROUP,
                version=_FLUX_VERSION,
                namespace=namespace,
                plural=_FLUX_PLURAL,
                name=sandbox_id,
                body=body,
            )
        except Exception as e:
            raise RuntimeError(f"flux update_expiration failed for {sandbox_id}: {e}") from e

    # ------------------------------------------------------------------
    # get_expiration
    # ------------------------------------------------------------------
    def get_expiration(self, workload: Any) -> Optional[datetime]:
        ts = (workload.get("spec") or {}).get("expires_at")
        if not ts:
            return None
        return _parse_datetime(ts)

    # ------------------------------------------------------------------
    # get_status — the state-mapping heart of the integration
    # ------------------------------------------------------------------
    def get_status(self, workload: Any) -> Dict[str, Any]:
        status = workload.get("status") or {}
        phase = status.get("phase", "")
        last_ts = status.get("last_transition_at")
        if not last_ts:
            last_ts = (workload.get("metadata") or {}).get("creationTimestamp")

        state, reason, message = _map_flux_phase(phase)
        return {
            "state": state,
            "reason": reason,
            "message": message,
            "last_transition_at": _format_datetime(_parse_datetime(last_ts)) if last_ts else None,
        }

    # ------------------------------------------------------------------
    # get_endpoint_info
    # ------------------------------------------------------------------
    def get_endpoint_info(self, workload: Any, port: int, sandbox_id: str) -> Optional[Endpoint]:
        # Gateway mode: defer to the shared ingress formatter.
        if self.ingress_config and self.ingress_config.mode == INGRESS_MODE_GATEWAY:
            ep = format_ingress_endpoint(self.ingress_config, sandbox_id, port)
            if ep is not None:
                return ep

        status = workload.get("status") or {}
        endpoints = status.get("endpoints") or []
        service_fqdn = status.get("service_fqdn")
        portmap = _parse_portmap(status.get("portmap"))

        # Hostport network mode (E2B expose-ports): the runtime returns the
        # node IP as the endpoint address and exposes sandbox ports via host
        # ports. Map the requested sandbox port to its host port; an unmapped
        # port keeps the requested port (CNI compatibility per requirement
        # 4.6). When a portmap exists we are in hostport mode — do NOT fall
        # back to service_fqdn/agent-pod endpoints, which are not valid access
        # paths for E2B hostport sandboxes.
        if portmap:
            host_port = portmap.get(str(port), port)
            addr = _portmap_endpoint_address(endpoints)
            if addr:
                return Endpoint(endpoint=_join_host_port(addr, host_port))
            return Endpoint(endpoint=str(host_port))

        # CNI mode: look for a port-specific endpoint first (the endpoints
        # carry address:port; match on the requested port).
        for ep in endpoints:
            if ep.get("port") == port and ep.get("endpoint"):
                return Endpoint(endpoint=ep["endpoint"])

        # Fall back to service FQDN or any available endpoint address. The
        # legacy fallback returns the endpoint address without rewriting the
        # port: the caller asked for `port`, so the answer must address that
        # port (previously an unrelated endpoint port was inherited).
        for ep in endpoints:
            if ep.get("endpoint"):
                addr = _strip_port(ep["endpoint"])
                return Endpoint(endpoint=_join_host_port(addr, port))
        if service_fqdn:
            return Endpoint(endpoint=_join_host_port(_strip_port(service_fqdn), port))
        return None

    # ------------------------------------------------------------------
    # patch_labels — override the K8s-custom-object default; use gRPC PatchSandbox
    # ------------------------------------------------------------------
    async def patch_labels(
        self,
        name: str,
        namespace: str,
        labels: Dict[str, Optional[str]],
    ) -> Dict[str, Any]:
        # proto3 has no null; encode None (delete) as empty string.
        proto_labels: Dict[str, str] = {}
        for k, v in (labels or {}).items():
            proto_labels[k] = v if v is not None else ""

        req = fluxsandbox_pb2.PatchSandboxRequest(
            sandbox_id=name,
            namespace=namespace or "",
            labels=proto_labels,
        )
        try:
            resp = await self._call("PatchSandbox", req)
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.NOT_FOUND:
                raise ValueError(f"sandbox {name} not found for patch_labels") from e
            raise RuntimeError(f"flux patch_sandbox failed: {e.details()}") from e

        if not resp.found or resp.sandbox is None:
            raise ValueError(f"sandbox {name} not found for patch_labels")
        return _proto_sandbox_to_dict(resp.sandbox)

    # ------------------------------------------------------------------
    # supports_image_auth
    # ------------------------------------------------------------------
    def supports_image_auth(self) -> bool:
        return False


# ======================================================================
# State mapping: flux CR phase -> OpenSandbox generic state
# ======================================================================
_FLUX_PHASE_MAP: Dict[str, Dict[str, str]] = {
    "Pending":       {"state": "Pending",    "reason": "CREATING",  "message": "Sandbox is being created"},
    "":              {"state": "Pending",    "reason": "CREATING",  "message": "Sandbox is being created"},
    "Bound":         {"state": "Allocated",  "reason": "IP_ASSIGNED", "message": "Sandbox slot is reserved"},
    "Running":       {"state": "Running",    "reason": "RUNNING",   "message": "Sandbox is running"},
    "Failed":        {"state": "Failed",     "reason": "FAILED",    "message": "Sandbox failed"},
    "Lost":          {"state": "Failed",     "reason": "LOST",      "message": "Sandbox runtime is lost"},
    "Terminating":   {"state": "Terminated", "reason": "TERMINATING", "message": "Sandbox is terminating"},
    "Deleted":       {"state": "Terminated", "reason": "DELETED",   "message": "Sandbox has been deleted"},
    "Pausing":       {"state": "Pending",    "reason": "PAUSING",   "message": "Sandbox is being paused"},
    "Paused":        {"state": "Paused",     "reason": "PAUSED",    "message": "Sandbox is paused"},
    "PauseFailed":   {"state": "Failed",     "reason": "PAUSE_FAILED", "message": "Sandbox pause failed"},
    "Resuming":      {"state": "Pending",    "reason": "RESUMING",  "message": "Sandbox is being resumed"},
    "ResumeFailed":  {"state": "Failed",     "reason": "RESUME_FAILED", "message": "Sandbox resume failed"},
    "Snapshotting":  {"state": "Running",   "reason": "SNAPSHOTTING", "message": "Sandbox is being snapshotted"},
}


def _map_flux_phase(phase: str) -> tuple:
    """Map a flux CR phase to (state, reason, message)."""
    entry = _FLUX_PHASE_MAP.get(phase)
    if entry is None:
        # Unknown phase: map to Pending with a descriptive message so the
        # create-wait loop keeps polling rather than failing opaquely.
        logger.warning("Unknown flux phase %r; mapping to Pending", phase)
        return ("Pending", "UNKNOWN", f"Unknown flux phase: {phase}")
    return (entry["state"], entry["reason"], entry["message"])


# ======================================================================
# Proto -> dict conversion
# ======================================================================
def _proto_sandbox_to_dict(sb: fluxsandbox_pb2.Sandbox) -> Dict[str, Any]:
    """Convert a proto Sandbox into the workload dict shape that
    _build_sandbox_from_workload (workload_mapper.py) expects.

    Required keys: metadata.{name,creationTimestamp,labels,annotations},
    spec.template.spec.containers[0].{image,command}, status.{phase,...}.
    """
    meta = sb.metadata if sb.metadata is not None else None
    spec = sb.spec if sb.spec is not None else None
    status = sb.status if sb.status is not None else None

    labels = {}
    annotations = {}
    name = ""
    creation_ts = None
    if meta is not None:
        name = meta.name
        labels = dict(meta.labels)
        annotations = dict(meta.annotations)
        if meta.HasField("creation_timestamp"):
            creation_ts = _format_datetime(meta.creation_timestamp.ToDatetime())

    # Build a spec.template.spec.containers[0] shape for the mapper.
    image_uri = ""
    command: List[str] = []
    node_selector: Dict[str, str] = {}
    expires_at = None
    if spec is not None:
        image_uri = spec.image
        command = list(spec.entrypoint)
        if spec.HasField("expires_at"):
            expires_at = _format_datetime(spec.expires_at.ToDatetime())
        if spec.HasField("template") and spec.template is not None and spec.template.HasField("spec"):
            pod_spec = spec.template.spec
            if pod_spec is not None:
                node_selector = dict(pod_spec.node_selector)
                # Prefer template container image/command if spec.image is empty.
                if pod_spec.containers:
                    c = pod_spec.containers[0]
                    if not image_uri and c.image:
                        image_uri = c.image
                    if not command and c.command:
                        command = list(c.command)

    phase = ""
    reason = ""
    message = ""
    last_transition = None
    endpoints: List[Dict[str, Any]] = []
    service_fqdn = ""
    portmap = ""
    if status is not None:
        phase = status.phase
        reason = status.reason
        message = status.message
        if status.HasField("last_transition_at"):
            last_transition = _format_datetime(status.last_transition_at.ToDatetime())
        for ep in status.endpoints:
            endpoints.append({
                "port": ep.port,
                "endpoint": ep.endpoint,
                "protocol": ep.protocol,
                "headers": dict(ep.headers),
            })
        service_fqdn = status.service_fqdn
        # E2B hostport mode: the controller publishes the sandbox-port→host-port
        # mapping in status.extra.portmap; absent in CNI mode. Over the wire
        # extra is a google.protobuf.Struct, not a dict — read it through the
        # fields map (a plain .get() would raise AttributeError).
        portmap = ""
        if status.HasField("extra"):
            v = status.extra.fields.get("portmap")
            if v is not None and v.WhichOneof("kind") == "string_value":
                portmap = v.string_value

    return {
        "metadata": {
            "name": name,
            "creationTimestamp": creation_ts,
            "labels": labels,
            "annotations": annotations,
        },
        "spec": {
            "template": {
                "spec": {
                    "containers": [{
                        "name": "sandbox",
                        "image": image_uri,
                        "command": command,
                    }],
                    "nodeSelector": node_selector,
                },
            },
            "expires_at": expires_at,
        },
        "status": {
            "phase": phase,
            "reason": reason,
            "message": message,
            "last_transition_at": last_transition,
            "endpoints": endpoints,
            "service_fqdn": service_fqdn,
            "portmap": portmap,
        },
    }


# ======================================================================
# Portmap helpers (E2B hostport network mode, requirement 4)
# ======================================================================
def _parse_portmap(raw: Any) -> Dict[str, int]:
    """Parse the CR status.portmap string ("8080:20123,9090:45678") into a
    {sandboxPort: hostPort} dict. Malformed entries are skipped. Empty/absent
    input → {} (CNI network mode)."""
    result: Dict[str, int] = {}
    if not raw or not isinstance(raw, str):
        return result
    for item in raw.split(","):
        item = item.strip()
        if not item or ":" not in item:
            continue
        sandbox_port, _, host_port = item.partition(":")
        sandbox_port = sandbox_port.strip()
        host_port = host_port.strip()
        if not sandbox_port.isdigit() or not host_port.isdigit():
            continue
        result[sandbox_port] = int(host_port)
    return result


def _portmap_endpoint_address(endpoints: List[Dict[str, Any]]) -> str:
    """Return the endpoint address (IP without port) for hostport mode. The
    runtime endpoint address is the node IP (PodSandboxStatus.Network.Ip);
    prefer it over any other listed address."""
    for ep in endpoints:
        endpoint = ep.get("endpoint")
        if not endpoint:
            continue
        addr = _strip_port(endpoint)
        if addr:
            return addr
    return ""


def _strip_port(endpoint: str) -> str:
    """Strip a trailing :port from an address. IPv6 literal addresses
    ([::1]:80 form) keep their bracketed host part."""
    if endpoint.count(":") > 1 and not endpoint.startswith("["):
        # Bare IPv6 literal without port — return as-is.
        return endpoint
    host, _, _ = endpoint.rpartition(":")
    return host if host else endpoint


def _join_host_port(addr: str, port: Any) -> str:
    """Join an address and port, bracketing bare IPv6 literals."""
    addr = str(addr)
    if addr.count(":") > 1 and not addr.startswith("["):
        addr = f"[{addr}]"
    return f"{addr}:{port}"


# ======================================================================
# Datetime helpers
# ======================================================================
def _parse_datetime(value: Any) -> Optional[datetime]:
    """Parse an ISO 8601 / RFC 3339 string or protobuf Timestamp into a datetime."""
    if value is None:
        return None
    if isinstance(value, datetime):
        return value
    if isinstance(value, timestamp_pb2.Timestamp):
        # A Timestamp with seconds=0 and nanos=0 is treated as unset.
        if value.seconds == 0 and value.nanos == 0:
            return None
        return value.ToDatetime()
    if isinstance(value, str):
        try:
            # Normalize trailing Z to +00:00 for fromisoformat (Python <3.11).
            return datetime.fromisoformat(value.replace("Z", "+00:00"))
        except ValueError:
            logger.warning("Could not parse datetime %r", value)
            return None
    return None


def _format_datetime(dt: Optional[datetime]) -> Optional[str]:
    """Format a datetime as an ISO 8601 string (UTC, with Z suffix)."""
    if dt is None:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    else:
        dt = dt.astimezone(timezone.utc)
    return dt.strftime("%Y-%m-%dT%H:%M:%SZ")
