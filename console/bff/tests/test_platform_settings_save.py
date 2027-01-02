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

import json

import pytest

from app import platform_settings
from app.config import Settings
from app.platform_settings import get_platform_settings, save_platform_settings


def _file_settings(tmp_path) -> Settings:
    return Settings(
        tenants_toml_path=str(tmp_path / "tenants.toml"),
        bff_session_secret="x" * 32,
        bff_admin_token="admin-token",
        bff_grafana_enabled=False,
        bff_grafana_url="",
        bff_grafana_dashboard_uid="",
        bff_prometheus_allow_internal=True,
        bff_platform_settings_path=str(tmp_path / "platform-settings.json"),
    )


@pytest.fixture
def file_settings(tmp_path, monkeypatch):
    monkeypatch.setattr(platform_settings, "_OVERRIDES", {})
    monkeypatch.setattr(platform_settings, "_PERSIST_MODE", "file")
    return _file_settings(tmp_path)


def test_rejected_recommendation_patch_does_not_apply_grafana_fields(file_settings, tmp_path):
    with pytest.raises(ValueError, match="cpuPercentile"):
        save_platform_settings(
            file_settings,
            {
                "enabled": True,
                "baseUrl": "http://10.0.0.10:3000",
                "dashboardSlug": "opensandbox-pod-node",
                "dashboardUid": "711161a",
                "resourceRecommendation": {"cpuPercentile": 0},
            },
        )

    assert platform_settings._OVERRIDES == {}
    effective = get_platform_settings(file_settings)
    assert effective["enabled"] is False
    assert effective["baseUrl"] == ""
    assert not (tmp_path / "platform-settings.json").exists()


def test_file_persistence_failure_keeps_previous_settings(file_settings, monkeypatch):
    platform_settings._OVERRIDES = {"refresh": "45s"}

    def fail_write(path, overrides):
        raise OSError("disk full")

    monkeypatch.setattr(platform_settings, "_write_platform_settings_file", fail_write)
    with pytest.raises(OSError):
        save_platform_settings(file_settings, {"refresh": "60s"})

    assert get_platform_settings(file_settings)["refresh"] == "45s"


def test_db_persistence_failure_keeps_previous_settings(file_settings, monkeypatch):
    from app.history import store as history_store

    platform_settings._OVERRIDES = {"refresh": "45s"}
    monkeypatch.setattr(platform_settings, "_PERSIST_MODE", "db")

    def fail_write(overrides):
        raise RuntimeError("database unavailable")

    monkeypatch.setattr(history_store, "save_platform_settings_to_db", fail_write)
    with pytest.raises(RuntimeError):
        save_platform_settings(file_settings, {"refresh": "60s"})

    assert get_platform_settings(file_settings)["refresh"] == "45s"


def test_file_replace_failure_keeps_existing_file_and_settings(
    file_settings, tmp_path, monkeypatch
):
    save_platform_settings(file_settings, {"refresh": "45s"})
    path = tmp_path / "platform-settings.json"
    original = path.read_text(encoding="utf-8")

    def fail_replace(src, dst):
        raise OSError("replace failed")

    monkeypatch.setattr(platform_settings.os, "replace", fail_replace)
    with pytest.raises(OSError):
        save_platform_settings(file_settings, {"refresh": "60s"})

    assert path.read_text(encoding="utf-8") == original
    assert [p.name for p in tmp_path.iterdir()] == ["platform-settings.json"]
    assert get_platform_settings(file_settings)["refresh"] == "45s"


def test_valid_patch_merges_and_persists_both_sections(file_settings, tmp_path):
    save_platform_settings(
        file_settings,
        {
            "enabled": True,
            "baseUrl": "http://10.0.0.10:3000",
            "dashboardSlug": "opensandbox-pod-node",
            "dashboardUid": "711161a",
            "resourceRecommendation": {"cpuPercentile": 90},
        },
    )

    effective = get_platform_settings(file_settings)
    assert effective["enabled"] is True
    assert effective["resourceRecommendation"]["cpuPercentile"] == 90
    stored = json.loads((tmp_path / "platform-settings.json").read_text(encoding="utf-8"))
    assert stored["enabled"] is True
    assert stored["resourceRecommendation"]["cpuPercentile"] == 90
