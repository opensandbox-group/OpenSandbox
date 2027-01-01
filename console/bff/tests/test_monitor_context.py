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

import asyncio
import json
import unittest
from unittest.mock import AsyncMock, patch

import httpx
from fastapi import HTTPException

from app.config import Settings
from app.monitor_context import _fetch_sandbox
from app.routes.proxy_utils import upstream_error_response


def _make_settings() -> Settings:
    return Settings(
        tenants_toml_path="tenants.toml",
        bff_session_secret="test-secret",
        bff_admin_token="test-token",
    )


class MonitorContextTests(unittest.TestCase):
    def test_fetch_sandbox_preserves_structured_upstream_error(self) -> None:
        settings = _make_settings()
        resp = httpx.Response(
            409,
            json={"code": "SANDBOX_PAUSED", "message": "sandbox is paused"},
        )
        with (
            patch(
                "app.monitor_context.api_key_for_tenant_name",
                return_value="tenant-key",
            ),
            patch(
                "app.monitor_context.LifecycleClient.request",
                new=AsyncMock(return_value=resp),
            ),
            self.assertRaises(HTTPException) as ctx,
        ):
            asyncio.run(_fetch_sandbox(settings, "tenant-a", "sbx-1"))

        self.assertEqual(ctx.exception.status_code, 409)
        self.assertEqual(
            ctx.exception.detail,
            {"code": "SANDBOX_PAUSED", "message": "sandbox is paused"},
        )

    def test_fetch_sandbox_wraps_plain_text_upstream_error(self) -> None:
        settings = _make_settings()
        resp = httpx.Response(502, text="bad gateway")
        with (
            patch(
                "app.monitor_context.api_key_for_tenant_name",
                return_value="tenant-key",
            ),
            patch(
                "app.monitor_context.LifecycleClient.request",
                new=AsyncMock(return_value=resp),
            ),
            self.assertRaises(HTTPException) as ctx,
        ):
            asyncio.run(_fetch_sandbox(settings, "tenant-a", "sbx-1"))

        self.assertEqual(ctx.exception.status_code, 502)
        self.assertEqual(
            ctx.exception.detail,
            {"code": "UPSTREAM_ERROR", "message": "bad gateway"},
        )

    def test_fetch_sandbox_wraps_non_dict_json_upstream_error(self) -> None:
        settings = _make_settings()
        resp = httpx.Response(429, json=["rate limited"])
        with (
            patch(
                "app.monitor_context.api_key_for_tenant_name",
                return_value="tenant-key",
            ),
            patch(
                "app.monitor_context.LifecycleClient.request",
                new=AsyncMock(return_value=resp),
            ),
            self.assertRaises(HTTPException) as ctx,
        ):
            asyncio.run(_fetch_sandbox(settings, "tenant-a", "sbx-1"))

        self.assertEqual(ctx.exception.status_code, 429)
        self.assertEqual(
            ctx.exception.detail,
            {"code": "UPSTREAM_ERROR", "message": "['rate limited']"},
        )

    def test_fetch_sandbox_normalizes_unstructured_dict_upstream_error(self) -> None:
        settings = _make_settings()
        resp = httpx.Response(500, json={"error": "boom"})
        with (
            patch(
                "app.monitor_context.api_key_for_tenant_name",
                return_value="tenant-key",
            ),
            patch(
                "app.monitor_context.LifecycleClient.request",
                new=AsyncMock(return_value=resp),
            ),
            self.assertRaises(HTTPException) as ctx,
        ):
            asyncio.run(_fetch_sandbox(settings, "tenant-a", "sbx-1"))

        self.assertEqual(ctx.exception.status_code, 500)
        self.assertEqual(
            ctx.exception.detail,
            {"code": "UPSTREAM_ERROR", "message": "{'error': 'boom'}"},
        )

    def test_upstream_error_response_matches_structured_body(self) -> None:
        response = upstream_error_response(
            httpx.Response(403, json={"code": "FORBIDDEN", "message": "denied"})
        )
        self.assertEqual(response.status_code, 403)
        self.assertEqual(
            json.loads(response.body.decode("utf-8")),
            {"code": "FORBIDDEN", "message": "denied"},
        )
