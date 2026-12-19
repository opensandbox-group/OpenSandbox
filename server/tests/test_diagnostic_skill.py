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

import shlex
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

import yaml
from fastapi.testclient import TestClient

from opensandbox_server.api import diagnostics
from opensandbox_server.services.diagnostics import DiagnosticContext, DiagnosticResult

REPO_ROOT = Path(__file__).resolve().parents[2]
SKILL_PATH = REPO_ROOT / "skills" / "troubleshoot-sandbox" / "SKILL.md"
SPEC_PATH = REPO_ROOT / "specs" / "diagnostic-api.yml"


def _extract_diagnostics_urls() -> list[str]:
    urls: list[str] = []
    for line in SKILL_PATH.read_text(encoding="utf-8").splitlines():
        if not line.lstrip().startswith("curl "):
            continue
        for token in shlex.split(line):
            if token.startswith(("http://", "https://")) and "/diagnostics/" in token:
                urls.append(token)
    return urls


def test_troubleshoot_skill_http_examples_match_openapi_spec() -> None:
    spec = yaml.safe_load(SPEC_PATH.read_text(encoding="utf-8"))
    parameters = spec["components"]["parameters"]
    urls = _extract_diagnostics_urls()
    seen_endpoints: set[str] = set()

    for raw_url in urls:
        parsed = urlsplit(raw_url)
        endpoint = parsed.path.rsplit("/", 1)[-1]
        seen_endpoints.add(endpoint)

        route = spec["paths"].get(f"/sandboxes/{{sandboxId}}/diagnostics/{endpoint}")
        assert route is not None, f"unknown diagnostics route in SKILL.md: {raw_url}"

        query = parse_qs(parsed.query)
        for item in route["get"].get("parameters", []):
            param = (
                parameters[item["$ref"].rsplit("/", 1)[-1]]
                if "$ref" in item
                else item
            )
            if param["in"] == "query" and param.get("required"):
                assert param["name"] in query, (
                    f"missing required query parameter {param['name']!r} in {raw_url}"
                )

    assert seen_endpoints == {"context", "logs", "events"}


def test_troubleshoot_skill_http_examples_succeed_against_app(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_sandbox_diagnostic_context(sandbox_id: str) -> DiagnosticContext:
            return DiagnosticContext(
                sandbox_id=sandbox_id,
                state="Running",
                backend_type="docker",
                backend_identifiers={},
            )

        @staticmethod
        def get_sandbox_log_diagnostics(
            sandbox_id: str,
            scope: str,
        ) -> DiagnosticResult:
            return DiagnosticResult(
                sandbox_id=sandbox_id,
                kind="logs",
                scope=scope,
                content="sample log line",
            )

        @staticmethod
        def get_sandbox_event_diagnostics(
            sandbox_id: str,
            scope: str,
        ) -> DiagnosticResult:
            return DiagnosticResult(
                sandbox_id=sandbox_id,
                kind="events",
                scope=scope,
                content="sample event line",
            )

    monkeypatch.setattr(diagnostics, "sandbox_service", StubService())

    urls = _extract_diagnostics_urls()
    assert urls, "expected diagnostics curl examples in SKILL.md"

    for raw_url in urls:
        parsed = urlsplit(raw_url.replace("<sandbox-id>", "sbx-001"))
        target = parsed.path if not parsed.query else f"{parsed.path}?{parsed.query}"
        response = client.get(target, headers=auth_headers)
        assert response.status_code == 200, f"{target} returned {response.status_code}: {response.text}"
        assert response.headers["content-type"].startswith("application/json")
