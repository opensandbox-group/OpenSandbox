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


def template_claim_names(template: dict[str, Any]) -> set[str]:
    """Return PVC names from the volumes in a Kubernetes PodTemplateSpec."""
    spec = template.get("spec") or {}
    if not isinstance(spec, dict) or not isinstance(spec.get("volumes"), list):
        return set()
    names = set()
    for volume in spec["volumes"]:
        claim = volume.get("persistentVolumeClaim") if isinstance(volume, dict) else None
        name = claim.get("claimName") if isinstance(claim, dict) else None
        if isinstance(name, str) and name:
            names.add(name)
    return names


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
