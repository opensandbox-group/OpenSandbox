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

import pytest

from app.build_context.service import (
    BuildContextError,
    _decode_file_body,
    _normalize_build_version,
    _normalize_remark,
    feature_meta,
    is_enabled,
)
from app.config import Settings


def _settings(**overrides: object) -> Settings:
    base = {
        "tenants_toml_path": "tenants.toml",
        "bff_session_secret": "x" * 32,
        "bff_admin_token": "token",
        "bff_history_enabled": False,
        "bff_image_build_enabled": True,
        "bff_image_build_oss_endpoint": "https://oss.example.com",
        "bff_image_build_oss_bucket": "bucket",
        "bff_image_build_oss_access_key_id": "id",
        "bff_image_build_oss_access_key_secret": "secret",
    }
    base.update(overrides)
    return Settings(**base)


def test_feature_disabled_without_history_pool():
    settings = _settings()
    assert is_enabled(settings) is False
    meta = feature_meta(settings)
    assert meta["persisted"] is False


def test_decode_utf8_and_base64():
    enc, data = _decode_file_body({"encoding": "utf-8", "content": "hello"})
    assert enc == "utf-8"
    assert data == b"hello"
    enc2, data2 = _decode_file_body({"encoding": "base64", "content": "aGVsbG8="})
    assert enc2 == "base64"
    assert data2 == b"hello"


def test_normalize_remark():
    assert _normalize_remark("  hello  ") == "hello"
    assert _normalize_remark("") == ""
    with pytest.raises(BuildContextError) as exc:
        _normalize_remark("x" * 513)
    assert exc.value.code == "REMARK_TOO_LONG"


def test_normalize_build_version():
    assert _normalize_build_version(" 1.2.3 ") == "1.2.3"
    with pytest.raises(BuildContextError) as exc:
        _normalize_build_version("  ")
    assert exc.value.code == "VERSION_REQUIRED"
    with pytest.raises(BuildContextError) as exc2:
        _normalize_build_version("x" * 65)
    assert exc2.value.code == "VERSION_TOO_LONG"


def test_decode_rejects_invalid_base64():
    with pytest.raises(BuildContextError) as exc:
        _decode_file_body({"encoding": "base64", "content": "not-base64!!!"})
    assert exc.value.code == "INVALID_BASE64"


def test_concurrent_put_file_merges_both_paths_without_dropping(monkeypatch):
    import threading
    from app.build_context import service as build_service
    from app.build_context import store as build_store

    state_lock = threading.Lock()
    stored_row = {
        "id": "ctx-1",
        "tenantId": "acme",
        "displayName": "demo",
        "dockerfilePath": "Dockerfile",
        "manifest": {"dockerfile": "Dockerfile", "files": {}},
    }

    class FakeOss:
        prefix = "console/image-build"

        def __init__(self, _settings):
            pass

        def put_bytes(self, key, data, **_kwargs):
            if key.endswith("/a.txt"):
                a_uploaded.set()
                b_committed.wait(timeout=2)

        def delete_object(self, _key):
            pass

    a_uploaded = threading.Event()
    b_committed = threading.Event()

    monkeypatch.setattr(build_service, "is_enabled", lambda _s: True)
    monkeypatch.setattr(build_service, "BuildContextOss", FakeOss)
    monkeypatch.setattr(
        build_store,
        "get_context",
        lambda _t, _c: {
            **stored_row,
            "manifest": {
                "dockerfile": "Dockerfile",
                "files": dict(stored_row["manifest"]["files"]),
            },
        },
    )

    def fake_mutate(tenant_id, context_id, mutator, **_kwargs):
        with state_lock:
            stored_row["manifest"] = mutator(dict(stored_row["manifest"]))
            return dict(stored_row)

    monkeypatch.setattr(build_store, "mutate_context_manifest", fake_mutate)

    settings = _settings()
    errors: list[Exception] = []

    def upload_a():
        try:
            build_service.put_file(
                settings, "acme", "ctx-1", "a.txt", {"encoding": "utf-8", "content": "aaa"}, "alice"
            )
        except Exception as exc:
            errors.append(exc)

    def upload_b():
        try:
            a_uploaded.wait(timeout=2)
            build_service.put_file(
                settings, "acme", "ctx-1", "b.txt", {"encoding": "utf-8", "content": "bbb"}, "alice"
            )
        except Exception as exc:
            errors.append(exc)
        finally:
            b_committed.set()

    t1 = threading.Thread(target=upload_a)
    t2 = threading.Thread(target=upload_b)
    t1.start()
    t2.start()
    t1.join(timeout=5)
    t2.join(timeout=5)

    assert not errors
    files = stored_row["manifest"]["files"]
    assert "a.txt" in files
    assert "b.txt" in files
