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
from unittest.mock import MagicMock

from app.platform_settings import _validate_resource_recommendation_patch

MEMORY = """max by (pod) (
  container_memory_working_set_bytes{namespace="{{namespace}}",pod=~"{{pod_regex}}",container!="",container!="POD"}
)"""

CPU = """sum by (pod) (
  rate(container_cpu_usage_seconds_total{namespace="{{namespace}}",pod=~"{{pod_regex}}",container!="",container!="POD"}[2m])
)"""


def test_validate_split_percentiles_and_legacy_fanout():
    patch = _validate_resource_recommendation_patch(
        {"cpuPercentile": 80, "memoryPercentile": 99, "percentile": 90},
        MagicMock(),
    )
    assert patch["cpuPercentile"] == 80
    assert patch["memoryPercentile"] == 99
    assert patch["percentile"] == 90

    legacy = _validate_resource_recommendation_patch({"percentile": 90}, MagicMock())
    assert legacy["percentile"] == 90
    assert legacy["cpuPercentile"] == 90
    assert legacy["memoryPercentile"] == 90

    with pytest.raises(ValueError, match="cpuPercentile"):
        _validate_resource_recommendation_patch({"cpuPercentile": 0}, MagicMock())
    with pytest.raises(ValueError, match="memoryPercentile"):
        _validate_resource_recommendation_patch({"memoryPercentile": 101}, MagicMock())


def test_validate_promql_with_pod_regex():
    patch = _validate_resource_recommendation_patch(
        {"memoryPromql": MEMORY, "cpuPromql": CPU},
        MagicMock(),
    )
    assert "{{pod_regex}}" in patch["memoryPromql"]


def test_validate_promql_normalizes_single_brace_namespace():
    mem = MEMORY.replace("{{namespace}}", "{namespace}")
    patch = _validate_resource_recommendation_patch(
        {"memoryPromql": mem, "cpuPromql": CPU},
        MagicMock(),
    )
    assert "{{namespace}}" in patch["memoryPromql"]


def test_validate_promql_rejects_missing_pod_placeholder():
    bad = MEMORY.replace('pod=~"{{pod_regex}}"', 'pod="sandbox-0"')
    with pytest.raises(ValueError, match="pod_regex"):
        _validate_resource_recommendation_patch({"memoryPromql": bad}, MagicMock())


def test_validate_grafana_patch_allows_empty_fields_when_disabled():
    from app.config import Settings
    from app.platform_settings import _validate_grafana_patch

    settings = Settings(
        tenants_toml_path="/tmp/tenants.toml",
        bff_session_secret="x" * 32,
        bff_admin_token="admin-token",
        bff_grafana_enabled=False,
        bff_grafana_url="",
        bff_grafana_dashboard_uid="",
    )
    patch = _validate_grafana_patch(
        {
            "enabled": False,
            "baseUrl": "",
            "dashboardSlug": "",
            "dashboardUid": "",
            "datasourceUid": "",
        },
        settings,
    )
    assert patch["enabled"] is False
    assert patch["baseUrl"] == ""
    assert patch["dashboardUid"] == ""


def test_validate_grafana_patch_requires_fields_when_enabled():
    from app.config import Settings
    from app.platform_settings import _validate_grafana_patch

    settings = Settings(
        tenants_toml_path="/tmp/tenants.toml",
        bff_session_secret="x" * 32,
        bff_admin_token="admin-token",
        bff_grafana_enabled=False,
        bff_grafana_url="",
        bff_grafana_dashboard_uid="",
        bff_prometheus_allow_internal=True,
    )
    with pytest.raises(ValueError, match="dashboardUid"):
        _validate_grafana_patch(
            {
                "enabled": True,
                "baseUrl": "http://10.0.0.10:3000",
                "dashboardSlug": "opensandbox-pod-node",
                "dashboardUid": "",
            },
            settings,
        )
