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

"""Per-sandbox ES512 caller-authentication key provisioning (OSEP-0025).

Generates ECDSA P-521 keypairs for egress sidecars. Private keys are delivered
only via read-only 0400 files inside the egress container (owned K8s Secret or
Docker ``put_archive`` tar injection) and discarded immediately server-side;
only the public JWK is stored on workload metadata for O(1) JWKS publication.
"""

from __future__ import annotations

import base64
import io
import json
import re
import secrets
import tarfile
import time
from dataclasses import dataclass
from typing import Any, Optional

from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.serialization import (
    Encoding,
    NoEncryption,
    PrivateFormat,
    load_pem_public_key,
)
from jwt import PyJWK
from jwt.algorithms import ECAlgorithm
from kubernetes.client import V1ObjectMeta, V1OwnerReference, V1Secret

from opensandbox_server.services.constants import (
    EGRESS_SIGNING_KEY_FILE,
    EGRESS_SIGNING_KEY_MOUNT_PATH,
    EGRESS_SIGNING_KID_FILE,
    EGRESS_SIGNING_SECRET_PREFIX,
)

# Frozen OSEP-0025 kid grammars (shared with Go egress and Python resolver SDK).
SIDECAR_KID_RE = re.compile(r"^sbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})$")
POOL_KID_RE = re.compile(
    r"^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$"
)
MAX_POOL_NAME_LEN = 253
ES512_COORD_BYTES = 66  # ceil(521 / 8)
DOCKER_SIGNING_SCOPE = "docker"


@dataclass(frozen=True)
class ParsedSidecarKid:
    raw: str
    scope: str
    sandbox_id: str
    incarnation: str


@dataclass(frozen=True)
class ParsedPoolKid:
    raw: str
    pool: str
    version: str


ParsedKid = ParsedSidecarKid | ParsedPoolKid


def parse_kid(kid: str) -> Optional[ParsedKid]:
    """Validate and parse an OSEP-0025 kid (sidecar or fast-sandbox pool)."""
    if not isinstance(kid, str):
        return None
    m = SIDECAR_KID_RE.fullmatch(kid)
    if m is not None:
        return ParsedSidecarKid(
            raw=kid,
            scope=m.group(1),
            sandbox_id=m.group(2),
            incarnation=m.group(3),
        )
    m = POOL_KID_RE.fullmatch(kid)
    if m is not None:
        pool = m.group(1)
        if len(pool) > MAX_POOL_NAME_LEN:
            return None
        return ParsedPoolKid(raw=kid, pool=pool, version=f"v{m.group(2)}")
    return None


def is_valid_kid(kid: str) -> bool:
    return parse_kid(kid) is not None


def ec_public_key_to_jwk(public_key: ec.EllipticCurvePublicKey, kid: str) -> dict[str, Any]:
    """Encode an EC P-521 public key as a canonical RFC 7517 public JWK via PyJWT."""
    if not isinstance(public_key.curve, ec.SECP521R1):
        raise ValueError(f"Expected P-521 EC public key, got {public_key.curve.name}")
    if not is_valid_kid(kid):
        raise ValueError(f"Invalid caller-auth kid: {kid!r}")
    jwk = ECAlgorithm.to_jwk(public_key, as_dict=True)
    return {
        "kty": jwk["kty"],
        "crv": jwk["crv"],
        "x": jwk["x"],
        "y": jwk["y"],
        "kid": kid,
        "alg": "ES512",
        "use": "sig",
    }


def validate_public_jwk(value: Any, *, expected_kid: Optional[str] = None) -> Optional[dict[str, Any]]:
    """Validate an EC P-521 ES512 public JWK via PyJWT (never accepts private 'd')."""
    if not isinstance(value, dict) or "d" in value:
        return None
    if (
        value.get("kty") != "EC"
        or value.get("crv") != "P-521"
        or value.get("alg") != "ES512"
        or value.get("use") != "sig"
    ):
        return None
    kid = value.get("kid")
    if not isinstance(kid, str) or not is_valid_kid(kid):
        return None
    if expected_kid is not None and kid != expected_kid:
        return None
    try:
        pyjwk = PyJWK.from_dict(value, algorithm="ES512")
    except Exception:
        return None
    if not isinstance(pyjwk.key, ec.EllipticCurvePublicKey) or not isinstance(
        pyjwk.key.curve, ec.SECP521R1
    ):
        return None
    return ec_public_key_to_jwk(pyjwk.key, kid)


def parse_recorded_jwk(raw: str, *, expected_kid: Optional[str] = None) -> Optional[dict[str, Any]]:
    """Decode and validate a workload-recorded EC P-521 JWK JSON string."""
    try:
        value = json.loads(raw)
    except (TypeError, ValueError):
        return None
    return validate_public_jwk(value, expected_kid=expected_kid)


def parse_public_key_bytes_to_jwk(raw: bytes, kid: str) -> Optional[dict[str, Any]]:
    """Parse signing.pub bytes (PEM SubjectPublicKeyInfo or public JWK JSON) into a canonical JWK."""
    if not is_valid_kid(kid):
        return None
    stripped = raw.strip()
    if not stripped:
        return None
    if stripped.startswith(b"{"):
        try:
            parsed = json.loads(stripped.decode("utf-8"))
        except Exception:
            return None
        if isinstance(parsed, dict):
            # Normalize standard P-521 public JWKs (e.g. PyJWT ECAlgorithm.to_jwk)
            # that omit optional kid/alg/use, while still rejecting mismatched values.
            parsed = {
                "kid": kid,
                "alg": "ES512",
                "use": "sig",
                **parsed,
            }
        return validate_public_jwk(parsed, expected_kid=kid)
    try:
        pub = load_pem_public_key(stripped)
    except Exception:
        return None
    if not isinstance(pub, ec.EllipticCurvePublicKey) or not isinstance(pub.curve, ec.SECP521R1):
        return None
    return ec_public_key_to_jwk(pub, kid)


@dataclass(frozen=True)
class SidecarSigningMaterial:
    """One per-sandbox ES512 keypair, split between private file and public JWK."""

    kid: str
    private_pem: str
    jwk: dict[str, Any]

    @property
    def incarnation(self) -> str:
        return self.kid.rsplit(".", 1)[-1]

    @property
    def jwk_json(self) -> str:
        return json.dumps(self.jwk, separators=(",", ":"), sort_keys=True)


def generate_sidecar_signing_material(
    sandbox_id: str,
    *,
    scope: str,
    incarnation: Optional[str] = None,
) -> SidecarSigningMaterial:
    """Generate a fresh EC P-521 keypair with kid sbx.<scope>.<sandboxId>.<incarnation>."""
    inc = incarnation if incarnation is not None else secrets.token_hex(6)
    kid = f"sbx.{scope}.{sandbox_id}.{inc}"
    if not is_valid_kid(kid):
        raise ValueError(
            f"Generated sidecar kid {kid!r} does not match OSEP-0025 grammar; "
            "refusing to provision caller-auth material"
        )
    private_key = ec.generate_private_key(ec.SECP521R1())
    private_pem = private_key.private_bytes(
        Encoding.PEM, PrivateFormat.PKCS8, NoEncryption()
    ).decode("ascii")
    jwk = ec_public_key_to_jwk(private_key.public_key(), kid)
    return SidecarSigningMaterial(kid=kid, private_pem=private_pem, jwk=jwk)


def build_egress_signing_secret_name(
    sandbox_id: str,
    *,
    incarnation: Optional[str] = None,
) -> str:
    """Derive a per-incarnation signing Secret name (RFC 1123 subdomain <= 253 chars)."""
    if incarnation:
        return f"{EGRESS_SIGNING_SECRET_PREFIX}-{sandbox_id}-{incarnation}"
    return f"{EGRESS_SIGNING_SECRET_PREFIX}-{sandbox_id}"


def build_egress_signing_secret(
    *,
    sandbox_id: str,
    private_pem: str,
    kid: str,
    owner_uid: str,
    owner_api_version: str,
    owner_kind: str,
    owner_name: Optional[str] = None,
    incarnation: Optional[str] = None,
    secret_name: Optional[str] = None,
) -> V1Secret:
    """Build an owned per-incarnation K8s Secret carrying signing.key and kid."""
    if not is_valid_kid(kid):
        raise ValueError(f"Invalid caller-auth kid: {kid!r}")
    resolved_name = secret_name or build_egress_signing_secret_name(
        sandbox_id, incarnation=incarnation
    )
    key_b64 = base64.b64encode(private_pem.encode("ascii")).decode("ascii")
    kid_b64 = base64.b64encode(kid.encode("ascii")).decode("ascii")
    return V1Secret(
        api_version="v1",
        kind="Secret",
        metadata=V1ObjectMeta(
            name=resolved_name,
            owner_references=[
                V1OwnerReference(
                    api_version=owner_api_version,
                    kind=owner_kind,
                    name=owner_name if owner_name is not None else sandbox_id,
                    uid=owner_uid,
                    controller=False,
                )
            ],
        ),
        type="Opaque",
        data={
            EGRESS_SIGNING_KEY_FILE: key_b64,
            EGRESS_SIGNING_KID_FILE: kid_b64,
        },
    )


def build_docker_signing_key_archive(
    private_pem: str,
    *,
    kid: str,
    mount_path: str = EGRESS_SIGNING_KEY_MOUNT_PATH,
) -> bytes:
    """Build an in-memory tar archive delivering 0400 signing.key and kid via Docker put_archive.

    Injecting directly into the egress sidecar rootfs before container start
    avoids host ``/tmp`` files, works across containerized/remote/Windows
    daemons, and guarantees automatic cleanup when the sidecar container is removed.
    """
    if not is_valid_kid(kid):
        raise ValueError(f"Invalid caller-auth kid: {kid!r}")
    parts = [p for p in mount_path.strip("/").split("/") if p]
    if not parts:
        raise ValueError(f"Invalid egress signing mount path: {mount_path!r}")
    now = int(time.time())
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode="w") as tar:
        # Leave existing top-level directory (e.g. /run) permissions untouched.
        start_idx = 1 if len(parts) > 1 else 0
        for idx in range(start_idx, len(parts)):
            dir_info = tarfile.TarInfo(name="/".join(parts[: idx + 1]))
            dir_info.type = tarfile.DIRTYPE
            dir_info.mode = 0o700 if idx == len(parts) - 1 else 0o755
            dir_info.uid = 0
            dir_info.gid = 0
            dir_info.mtime = now
            tar.addfile(dir_info)

        base_dir = "/".join(parts)
        for filename, payload in (
            (EGRESS_SIGNING_KEY_FILE, private_pem.encode("ascii")),
            (EGRESS_SIGNING_KID_FILE, kid.encode("ascii")),
        ):
            file_info = tarfile.TarInfo(name=f"{base_dir}/{filename}")
            file_info.type = tarfile.REGTYPE
            file_info.size = len(payload)
            file_info.mode = 0o400
            file_info.uid = 0
            file_info.gid = 0
            file_info.mtime = now
            tar.addfile(file_info, io.BytesIO(payload))
    return stream.getvalue()
