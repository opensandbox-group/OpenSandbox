# Copyright 2025 The OpenSandbox Authors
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
Volume helper utilities for Kubernetes pod specs.
"""

import logging
from typing import Any, Dict, List

from kubernetes.client import V1ObjectMeta, V1PersistentVolumeClaim

from opensandbox_server.api.schema import PVCProvisioning, Volume

logger = logging.getLogger(__name__)


def _template_volumes(template: dict) -> list[dict]:
    match template:
        case {"spec": {"volumes": list(volumes)}}:
            return [v for v in volumes if isinstance(v, dict)]
    return []


def template_claim_names(template: dict) -> set[str]:
    names = set()
    for volume in _template_volumes(template):
        match volume:
            case {"persistentVolumeClaim": {"claimName": str(name)}} if name:
                names.add(name)
    return names


def _patch_drops_field(patch: dict, field: str) -> bool:
    return patch.get("$patch") == "delete" or (
        "$retainKeys" in patch and field not in patch["$retainKeys"]
    )


def _shard_claim_names(base: dict[str, str], patch: dict) -> set[str]:
    pod = patch.get("spec", {})
    if pod is None or _patch_drops_field(patch, "spec") or _patch_drops_field(pod, "volumes"):
        return set()
    volumes = pod.get("volumes", [])
    if volumes is None:
        return set()
    replacing = patch.get("$patch") == "replace" or pod.get("$patch") == "replace"
    if replacing or any(v.get("$patch") == "replace" for v in volumes):
        return template_claim_names(patch)

    claims = base.copy()
    # Kubernetes removes named list entries before merging the remaining entries by name.
    for v in volumes:
        if v.get("$patch") == "delete":
            claims.pop(v["name"], None)
    for v in volumes:
        if "$patch" in v:
            continue
        name = v["name"]
        source = v.get("persistentVolumeClaim", {})
        if (
            source is None
            or _patch_drops_field(v, "persistentVolumeClaim")
            or _patch_drops_field(source, "claimName")
        ):
            claims.pop(name, None)
        elif "claimName" in source or source.get("$patch") == "replace":
            claims[name] = source.get("claimName")
    return {name for name in claims.values() if name}


def batch_claim_names(spec: dict) -> set[str]:
    """Resolve the PVC field of each shard using Pod volumes' strategic merge key, name."""
    template = spec.get("template") or {}
    patches = spec.get("shardPatches") or []
    if not patches:
        return template_claim_names(template)

    base = {}
    for volume in _template_volumes(template):
        match volume:
            case {"name": str(name), "persistentVolumeClaim": {"claimName": str(claim)}}:
                base[name] = claim
    replicas = spec.get("replicas", 1)
    # A scaled-to-zero workload retains its declared storage for the next scale-up.
    names = set(base.values()) if not replicas or replicas > len(patches) else set()
    for patch in patches[: replicas or len(patches)]:
        try:
            names.update(_shard_claim_names(base, patch or {}))
        except (AttributeError, KeyError, TypeError):
            # The CRD accepts unstructured patches. Retain their declared PVCs and
            # the base PVCs without blocking release of unrelated claims.
            names.update(base.values())
            names.update(template_claim_names(patch))
    return names


def pool_claim_refs(template: dict, namespace: str) -> set[tuple[str, str]]:
    refs = {(namespace, name) for name in template_claim_names(template)}
    for volume in _template_volumes(template):
        match volume:
            case {"ephemeral": {"volumeClaimTemplate": {"spec": dict(spec)}}}:
                for key in ("dataSource", "dataSourceRef"):
                    source = spec.get(key)
                    match source:
                        case {"kind": "PersistentVolumeClaim", "name": str(name)} if (
                            name and not source.get("apiGroup")
                        ):
                            ns = source.get("namespace") if key == "dataSourceRef" else None
                            if isinstance(ns or namespace, str):
                                refs.add((ns or namespace, name))
    return refs


def build_pvc(
    namespace: str, request: PVCProvisioning, default_size: str, labels: dict
) -> V1PersistentVolumeClaim:
    spec = {
        "accessModes": request.access_modes or ["ReadWriteOnce"],
        "resources": {"requests": {"storage": request.storage or default_size}},
    }
    if request.storage_class is not None:
        spec["storageClassName"] = request.storage_class
    return V1PersistentVolumeClaim(
        metadata=V1ObjectMeta(namespace=namespace, name=request.claim_name, labels=labels or None),
        spec=spec,
    )


def _get_pvc_source_read_only_policies(volumes: List[Volume]) -> Dict[str, bool]:
    """Keep a PVC source read-only only when every mount of that claim is read-only."""
    policies: Dict[str, bool] = {}
    for vol in volumes:
        if vol.pvc is None:
            continue

        claim_name = vol.pvc.claim_name
        policies[claim_name] = policies.get(claim_name, True) and vol.read_only

    return policies


def apply_volumes_to_pod_spec(
    pod_spec: Dict[str, Any],
    volumes: List[Volume],
) -> None:
    """Apply user-specified volumes to a pod spec in-place."""
    containers = pod_spec.get("containers", [])
    if not containers:
        logger.warning("No containers in pod spec, skipping volume mounts")
        return

    main_container = containers[0]
    mounts = main_container.get("volumeMounts", [])
    pod_volumes = pod_spec.get("volumes", [])

    existing_volume_names = {v.get("name") for v in pod_volumes if isinstance(v, dict)}
    pvc_to_volume_name: Dict[str, str] = {}
    pvc_source_read_only = _get_pvc_source_read_only_policies(volumes)

    for vol in volumes:
        vol_name = vol.name

        if vol_name in existing_volume_names:
            raise ValueError(
                f"Volume name '{vol_name}' conflicts with an internal volume. "
                "Please use a different volume name."
            )

        if vol.pvc is not None:
            pvc_claim_name = vol.pvc.claim_name

            if pvc_claim_name not in pvc_to_volume_name:
                pod_volumes.append({
                    "name": vol_name,
                    "persistentVolumeClaim": {
                        "claimName": pvc_claim_name,
                        "readOnly": pvc_source_read_only[pvc_claim_name],
                    },
                })
                pvc_to_volume_name[pvc_claim_name] = vol_name
                existing_volume_names.add(vol_name)

            mount = {
                "name": pvc_to_volume_name[pvc_claim_name],
                "mountPath": vol.mount_path,
                "readOnly": vol.read_only,
            }
            if vol.sub_path:
                mount["subPath"] = vol.sub_path
            mounts.append(mount)

            logger.info(
                f"Added PVC volume '{pvc_to_volume_name[pvc_claim_name]}' "
                f"(claim: {pvc_claim_name}, read_only={vol.read_only}) mounted "
                f"at '{vol.mount_path}' for sandbox"
            )
        elif vol.host is not None:
            host_path = vol.host.path

            pod_volumes.append({
                "name": vol_name,
                "hostPath": {
                    "path": host_path,
                    "type": "DirectoryOrCreate",
                },
            })

            mount = {
                "name": vol_name,
                "mountPath": vol.mount_path,
                "readOnly": vol.read_only,
            }
            if vol.sub_path:
                mount["subPath"] = vol.sub_path
            mounts.append(mount)

            logger.info(
                f"Added hostPath volume '{vol_name}' (path: {host_path}) mounted at '{vol.mount_path}' for sandbox"
            )
        else:
            raise ValueError(
                f"Volume '{vol_name}' has no supported backend specified. "
                "Supported backends: pvc, host"
            )

    pod_spec["volumes"] = pod_volumes
    main_container["volumeMounts"] = mounts
