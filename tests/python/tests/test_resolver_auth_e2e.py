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

"""Cross-component OSEP-0025 ES512 caller-auth closed-loop E2E tests.

Exercises all three real components across process and TLS boundaries:
1. ``server``: real FastAPI + Uvicorn HTTPS JWKS server with ``AuthMiddleware``,
   ``JWKSService``, ``generate_sidecar_signing_material``,
   ``build_docker_signing_key_archive``, and ``build_egress_signing_rotation_patch``.
2. ``sdks/sandbox/python``: real ``opensandbox.resolver_auth.CredentialVaultCallerAuth``
   running inside a real HTTP ``POST /resolve`` server with CA-pinned HTTPS JWKS fetches.
3. ``components/egress``: real Go egress (``LoadResolverCredentialSigner`` ->
   ``defaultResolverCredentialProvider`` -> ``NewResolverClient.Resolve``) reading an
   extracted ``0400`` ``signing.key`` and verifying rotation/revocation end to end.
"""

from __future__ import annotations

import base64
import datetime as dt
import io
import ipaddress
import json
import os
import re
import shutil
import socket
import ssl
import subprocess
import tarfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import httpx
import jwt
import pytest
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID
from opensandbox.resolver_auth import (
    CREDENTIAL_HEADER,
    DEFAULT_ISSUER,
    CredentialVaultCallerAuth,
    VerifyError,
    canonical_resolver_audience,
)

REPO_ROOT = Path(__file__).resolve().parents[3]
SERVER_DIR = REPO_ROOT / "server"
EGRESS_DIR = REPO_ROOT / "components" / "egress"
JWKS_SERVER_SCRIPT = Path(__file__).resolve().parent / "support" / "jwks_https_server.py"
API_KEY = "live-e2e-api-key"


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def _find_server_python() -> Path | None:
    for candidate in (
        SERVER_DIR / ".venv" / "bin" / "python",
        SERVER_DIR / ".venv" / "Scripts" / "python.exe",
    ):
        if candidate.is_file():
            return candidate
    return None


def _has_compatible_go_toolchain() -> bool:
    go_bin = shutil.which("go")
    if not go_bin or not EGRESS_DIR.is_dir():
        return False
    try:
        out = subprocess.check_output([go_bin, "version"], text=True, timeout=5)
    except Exception:
        return False
    m = re.search(r"go(\d+)\.(\d+)", out)
    if not m:
        return False
    return (int(m.group(1)), int(m.group(2))) >= (1, 26)


def _generate_tls_ca_and_leaf(tmp_path: Path) -> tuple[Path, Path, Path]:
    now = dt.datetime.now(dt.timezone.utc)
    ca_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    ca_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "OpenSandbox Test CA")])
    ca_cert = (
        x509.CertificateBuilder()
        .subject_name(ca_name)
        .issuer_name(ca_name)
        .public_key(ca_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - dt.timedelta(minutes=5))
        .not_valid_after(now + dt.timedelta(hours=1))
        .add_extension(x509.BasicConstraints(ca=True, path_length=0), critical=True)
        .add_extension(
            x509.SubjectKeyIdentifier.from_public_key(ca_key.public_key()),
            critical=False,
        )
        .add_extension(
            x509.AuthorityKeyIdentifier.from_issuer_public_key(ca_key.public_key()),
            critical=False,
        )
        .add_extension(
            x509.KeyUsage(
                digital_signature=True,
                key_cert_sign=True,
                crl_sign=True,
                content_commitment=False,
                key_encipherment=False,
                data_encipherment=False,
                key_agreement=False,
                encipher_only=False,
                decipher_only=False,
            ),
            critical=True,
        )
        .sign(ca_key, hashes.SHA256())
    )

    leaf_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    leaf_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "127.0.0.1")])
    leaf_cert = (
        x509.CertificateBuilder()
        .subject_name(leaf_name)
        .issuer_name(ca_name)
        .public_key(leaf_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - dt.timedelta(minutes=5))
        .not_valid_after(now + dt.timedelta(hours=1))
        .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True)
        .add_extension(
            x509.SubjectKeyIdentifier.from_public_key(leaf_key.public_key()),
            critical=False,
        )
        .add_extension(
            x509.AuthorityKeyIdentifier.from_issuer_public_key(ca_key.public_key()),
            critical=False,
        )
        .add_extension(
            x509.SubjectAlternativeName(
                [
                    x509.IPAddress(ipaddress.IPv4Address("127.0.0.1")),
                    x509.DNSName("localhost"),
                ]
            ),
            critical=False,
        )
        .add_extension(
            x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]),
            critical=False,
        )
        .sign(ca_key, hashes.SHA256())
    )

    ca_pem = tmp_path / "ca.pem"
    cert_pem = tmp_path / "server.crt"
    key_pem = tmp_path / "server.key"
    ca_pem.write_bytes(ca_cert.public_bytes(serialization.Encoding.PEM))
    cert_pem.write_bytes(leaf_cert.public_bytes(serialization.Encoding.PEM))
    key_pem.write_bytes(
        leaf_key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        )
    )
    return ca_pem, cert_pem, key_pem


class _LiveHTTPSJWKSServerProcess:
    """Runs the real opensandbox_server HTTPS JWKS harness in a child process."""

    def __init__(self, tmp_path: Path, server_python: Path) -> None:
        self.ca_pem, self.cert_pem, self.key_pem = _generate_tls_ca_and_leaf(tmp_path)
        self.port = _free_port()
        self.base_url = f"https://127.0.0.1:{self.port}"
        self.jwks_base = f"{self.base_url}/v1/credential-vault"
        self._server_python = server_python
        self._proc: subprocess.Popen[str] | None = None
        self._http = httpx.Client(
            base_url=self.base_url,
            verify=ssl.create_default_context(cafile=str(self.ca_pem)),
            headers={"OPEN-SANDBOX-API-KEY": API_KEY},
            timeout=5.0,
        )

    def __enter__(self) -> _LiveHTTPSJWKSServerProcess:
        self._proc = subprocess.Popen(
            [
                str(self._server_python),
                str(JWKS_SERVER_SCRIPT),
                "--port",
                str(self.port),
                "--cert",
                str(self.cert_pem),
                "--key",
                str(self.key_pem),
                "--api-key",
                API_KEY,
            ],
            cwd=str(SERVER_DIR),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        deadline = time.monotonic() + 15.0
        while time.monotonic() < deadline:
            if self._proc.poll() is not None:
                stdout, stderr = self._proc.communicate(timeout=2)
                raise RuntimeError(
                    f"HTTPS JWKS server exited early ({self._proc.returncode}):\n{stdout}\n{stderr}"
                )
            try:
                resp = self._http.get("/health")
                if resp.status_code == 200:
                    return self
            except httpx.HTTPError:
                pass
            time.sleep(0.05)
        raise RuntimeError("HTTPS JWKS server failed to become ready within 15s")

    def __exit__(self, *_exc: object) -> None:
        self._http.close()
        if self._proc is not None:
            self._proc.terminate()
            try:
                self._proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self._proc.kill()
                self._proc.wait(timeout=5)

    def register_pool_key(self, secret_name: str, kid: str, pub_pem: str) -> None:
        resp = self._http.post(
            "/_test/pool",
            json={"secret_name": secret_name, "kid": kid, "pub_pem": pub_pem},
        )
        resp.raise_for_status()

    def provision_sidecar(self, scope: str, sandbox_id: str) -> dict[str, Any]:
        resp = self._http.post(f"/_test/sidecar/{scope}/{sandbox_id}")
        resp.raise_for_status()
        return resp.json()

    def rotate_sidecar(self, scope: str, sandbox_id: str) -> dict[str, Any]:
        resp = self._http.post(f"/_test/sidecar/{scope}/{sandbox_id}/rotate")
        resp.raise_for_status()
        return resp.json()

    def delete_sidecar(self, scope: str, sandbox_id: str) -> None:
        resp = self._http.delete(f"/_test/sidecar/{scope}/{sandbox_id}")
        resp.raise_for_status()


def _extract_archive_to_dir(archive_b64: str, mount_path: str, dest_root: Path) -> Path:
    archive_bytes = base64.b64decode(archive_b64)
    dest_root.mkdir(parents=True, exist_ok=True)
    with tarfile.open(fileobj=io.BytesIO(archive_bytes), mode="r:") as tar:
        for member in tar.getmembers():
            target = dest_root / member.name
            if member.isdir():
                target.mkdir(parents=True, exist_ok=True)
                os.chmod(target, member.mode)
            elif member.isfile():
                target.parent.mkdir(parents=True, exist_ok=True)
                extracted = tar.extractfile(member)
                assert extracted is not None
                target.write_bytes(extracted.read())
                os.chmod(target, member.mode)
    return dest_root / mount_path.lstrip("/")


def _require_or_skip(condition: bool, reason: str) -> None:
    if condition:
        return
    if os.getenv("OPENSANDBOX_REQUIRE_RESOLVER_AUTH_E2E") == "1":
        pytest.fail(reason)
    pytest.skip(reason)


def test_https_jwks_server_and_resolver_sdk_closed_loop(tmp_path: Path) -> None:
    """Real opensandbox_server HTTPS JWKS process + real Python SDK CredentialVaultCallerAuth."""
    server_python = _find_server_python()
    _require_or_skip(
        server_python is not None,
        "server/.venv not available for cross-component HTTPS JWKS server test",
    )
    assert server_python is not None

    with _LiveHTTPSJWKSServerProcess(tmp_path, server_python) as server:
        # 1. Register a Fast Sandbox pool key and provision a sidecar key on the live HTTPS server.
        pool_key = ec.generate_private_key(ec.SECP521R1())
        pool_kid = "pool.team.a.v1"
        pool_pub_pem = pool_key.public_key().public_bytes(
            serialization.Encoding.PEM,
            serialization.PublicFormat.SubjectPublicKeyInfo,
        ).decode("ascii")
        server.register_pool_key("pool-team-a-v1", pool_kid, pool_pub_pem)

        sandbox_id = "sbx-https-e2e-1"
        initial = server.provision_sidecar("docker", sandbox_id)

        # 2. Verify live AuthMiddleware over HTTPS: valid kid is public; POST/malformed/traversal -> 401.
        with httpx.Client(
            verify=ssl.create_default_context(cafile=str(server.ca_pem))
        ) as unauth_http:
            ok_resp = unauth_http.get(f"{server.jwks_base}/jwks/{initial['kid']}")
            assert ok_resp.status_code == 200
            assert ok_resp.json() == {"keys": [initial["jwk"]]}

            assert unauth_http.post(f"{server.jwks_base}/jwks/{initial['kid']}").status_code == 401
            assert unauth_http.get(f"{server.jwks_base}/jwks/pool-a:v1").status_code == 401
            assert unauth_http.get(f"{server.jwks_base}/jwks/..%2Fsandboxes").status_code == 401

        aud = canonical_resolver_audience("https://resolver.internal:443/")
        now_box = [int(time.time())]

        def mint_token(private_key_pem: str, kid: str, sub: str) -> str:
            priv = serialization.load_pem_private_key(
                private_key_pem.encode("ascii"), password=None
            )
            assert isinstance(priv, ec.EllipticCurvePrivateKey)
            return jwt.encode(
                {
                    "iss": DEFAULT_ISSUER,
                    "aud": aud,
                    "sub": sub,
                    "iat": now_box[0] - 5,
                    "exp": now_box[0] + 895,
                    "jti": f"jti-{now_box[0]}-{kid}",
                },
                priv,
                algorithm="ES512",
                headers={"typ": "JWT", "kid": kid},
            )

        # 3. Without pinned CA cert, real HTTPS TLS verification fails closed.
        with CredentialVaultCallerAuth(
            jwks_base=server.jwks_base,
            expected_aud=aud,
            now=lambda: float(now_box[0]),
        ) as untrusted_auth:
            with pytest.raises(VerifyError) as exc_info:
                untrusted_auth.verify_caller(
                    mint_token(initial["private_pem"], initial["kid"], sandbox_id),
                    document_subject=sandbox_id,
                )
            assert exc_info.value.code == "unknown_kid"

        # 4. With pinned CA cert, verify sidecar + pool keys, rotation revocation, and deletion.
        with CredentialVaultCallerAuth(
            jwks_base=server.jwks_base,
            expected_aud=aud,
            allowed_pools=["team.a"],
            ca_cert=server.ca_pem,
            now=lambda: float(now_box[0]),
        ) as auth:
            assert (
                auth.verify_caller(
                    mint_token(initial["private_pem"], initial["kid"], sandbox_id),
                    document_subject=sandbox_id,
                )
                == sandbox_id
            )
            assert auth.jwks_fetch_count == 1

            pool_priv_pem = pool_key.private_bytes(
                serialization.Encoding.PEM,
                serialization.PrivateFormat.PKCS8,
                serialization.NoEncryption(),
            ).decode("ascii")
            assert (
                auth.verify_caller(
                    mint_token(pool_priv_pem, pool_kid, "fsb-42"),
                    document_subject="fsb-42",
                )
                == "fsb-42"
            )
            assert auth.jwks_fetch_count == 2

            # Disallowed pool rejected locally with zero HTTPS fetches.
            with pytest.raises(VerifyError) as exc_info:
                auth.verify_caller(
                    mint_token(pool_priv_pem, "pool.team.b.v1", "fsb-42"),
                    document_subject="fsb-42",
                )
            assert exc_info.value.code == "pool_not_allowed"
            assert auth.jwks_fetch_count == 2

            # Rotate sidecar key on the server -> advance past 15m TTL -> old kid gets 404.
            rotated = server.rotate_sidecar("docker", sandbox_id)
            now_box[0] += 905
            with pytest.raises(VerifyError) as exc_info:
                auth.verify_caller(
                    mint_token(initial["private_pem"], initial["kid"], sandbox_id),
                    document_subject=sandbox_id,
                )
            assert exc_info.value.code == "unknown_kid"

            # New rotated kid succeeds over real HTTPS.
            assert (
                auth.verify_caller(
                    mint_token(rotated["private_pem"], rotated["kid"], sandbox_id),
                    document_subject=sandbox_id,
                )
                == sandbox_id
            )

            # Delete sandbox -> rotated kid revoked on next refresh.
            server.delete_sidecar("docker", sandbox_id)
            now_box[0] += 905
            with pytest.raises(VerifyError) as exc_info:
                auth.verify_caller(
                    mint_token(rotated["private_pem"], rotated["kid"], sandbox_id),
                    document_subject=sandbox_id,
                )
            assert exc_info.value.code == "unknown_kid"


def test_three_party_go_egress_python_resolver_https_server_e2e(tmp_path: Path) -> None:
    """Full 3-party loop: real Go egress -> real Python SDK resolver -> real HTTPS server."""
    server_python = _find_server_python()
    _require_or_skip(
        server_python is not None,
        "server/.venv not available for cross-component HTTPS JWKS server test",
    )
    assert server_python is not None
    _require_or_skip(
        _has_compatible_go_toolchain(),
        "go >= 1.26 not available in this environment",
    )

    sandbox_id = "sbx-3party-e2e"

    with _LiveHTTPSJWKSServerProcess(tmp_path, server_python) as jwks_server:
        resolver_port = _free_port()
        resolver_url = f"http://127.0.0.1:{resolver_port}"
        expected_aud = canonical_resolver_audience(resolver_url)

        auth = CredentialVaultCallerAuth(
            jwks_base=jwks_server.jwks_base,
            expected_aud=expected_aud,
            ca_cert=jwks_server.ca_pem,
            max_cache_age=0.2,
            negative_ttl=0.2,
        )
        seen_events: list[tuple[int, str]] = []

        class _ResolverHandler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                return

            def do_POST(self) -> None:  # noqa: N802
                if self.path != "/resolve":
                    self.send_response(404)
                    self.end_headers()
                    return
                length = int(self.headers.get("Content-Length", "0"))
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                cred = self.headers.get(CREDENTIAL_HEADER, "")
                try:
                    verified_sub = auth.verify_caller(
                        cred, document_subject=payload["subject"]
                    )
                except VerifyError as exc:
                    seen_events.append((401, exc.code))
                    body = json.dumps({"error": exc.code}).encode("utf-8")
                    self.send_response(401)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return

                kid = jwt.get_unverified_header(cred)["kid"]
                seen_events.append((200, kid))
                body = json.dumps(
                    {
                        "headers": {
                            "x-verified-subject": verified_sub,
                            "x-verified-kid": kid,
                        }
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        resolver_httpd = ThreadingHTTPServer(("127.0.0.1", resolver_port), _ResolverHandler)
        resolver_thread = threading.Thread(target=resolver_httpd.serve_forever, daemon=True)
        resolver_thread.start()

        def run_go_egress(key_dir: Path, kid: str, expect: str) -> None:
            env = dict(os.environ)
            env.update(
                {
                    "OPENSANDBOX_LIVE_RESOLVER_URL": resolver_url,
                    "OPENSANDBOX_LIVE_EXPECT": expect,
                    "OPENSANDBOX_EGRESS_SANDBOX_ID": sandbox_id,
                    "OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR": str(key_dir),
                    "OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID": kid,
                }
            )
            proc = subprocess.run(
                [
                    "go",
                    "test",
                    "-count=1",
                    "-v",
                    "-run",
                    "^TestLiveExternalResolverLoop$",
                    "./pkg/credentialvault",
                ],
                cwd=str(EGRESS_DIR),
                env=env,
                capture_output=True,
                text=True,
                timeout=60,
            )
            assert proc.returncode == 0, (
                f"Go egress failed:\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}"
            )

        try:
            # Step A: Provision initial key on HTTPS server, extract 0400 Docker tar, run Go egress.
            initial = jwks_server.provision_sidecar("docker", sandbox_id)
            key_dir_v1 = _extract_archive_to_dir(
                initial["archive_b64"], initial["mount_path"], tmp_path / "rootfs-v1"
            )
            run_go_egress(key_dir_v1, initial["kid"], expect="ok")
            assert seen_events[-1] == (200, initial["kid"])
            assert auth.jwks_fetch_count == 1

            # Step B: Rotate key on HTTPS server, let short cache TTL expire, old Go key -> 401.
            rotated = jwks_server.rotate_sidecar("docker", sandbox_id)
            time.sleep(0.25)
            run_go_egress(key_dir_v1, initial["kid"], expect="caller_auth_rejected")
            assert seen_events[-1] == (401, "unknown_kid")

            # Step C: Deliver rotated 0400 tar to Go egress -> 200 OK with new kid.
            key_dir_v2 = _extract_archive_to_dir(
                rotated["archive_b64"], rotated["mount_path"], tmp_path / "rootfs-v2"
            )
            run_go_egress(key_dir_v2, rotated["kid"], expect="ok")
            assert seen_events[-1] == (200, rotated["kid"])
        finally:
            resolver_httpd.shutdown()
            resolver_httpd.server_close()
            resolver_thread.join(timeout=5.0)
            auth.close()
