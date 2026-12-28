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

from datetime import datetime, timezone

from app.history.store import (
    _aggregate_created_series,
    _aggregate_label_stats,
    _aggregate_period_history_stats,
    _explicit_cpu_memory,
    _normalize_label_stat_filters,
    _validate_created_bucket,
    _tenant_history_scope,
)


def test_tenant_history_scope_includes_blank_name_in_the_same_namespace():
    clause, params = _tenant_history_scope("tenant-a", "ns-tenant-a", alias="h")
    assert clause == (
        "(h.tenant_name = %s OR ((h.tenant_name IS NULL OR btrim(h.tenant_name) = '') "
        "AND h.namespace = %s))"
    )
    assert params == ["tenant-a", "ns-tenant-a"]


def test_tenant_history_scope_is_name_only_without_namespace():
    assert _tenant_history_scope("tenant-a", "  ") == ("tenant_name = %s", ["tenant-a"])
    assert _tenant_history_scope(None, "ns-tenant-a") == ("", [])


def test_period_history_stats_keeps_overlap_and_splits_tenants():
    now = datetime(2026, 10, 12, tzinfo=timezone.utc)
    period_from = datetime(2026, 10, 1, tzinfo=timezone.utc)
    period_to = datetime(2026, 11, 1, tzinfo=timezone.utc)
    rows = [
        {
            "tenant_name": "alpha",
            "state": "Terminated",
            "deleted_at": datetime(2026, 10, 2, tzinfo=timezone.utc),
            "ended_at": datetime(2026, 10, 2, tzinfo=timezone.utc),
            "lifecycle_created_at": datetime(2026, 10, 1, tzinfo=timezone.utc),
            "wall_clock_seconds": 86400,
        },
        {
            "tenant_name": "alpha",
            "state": "Running",
            "deleted_at": None,
            "lifecycle_created_at": datetime(2026, 10, 11, tzinfo=timezone.utc),
        },
        {
            "tenant_name": "beta",
            "state": "Terminated",
            "deleted_at": datetime(2026, 9, 1, tzinfo=timezone.utc),
            "ended_at": datetime(2026, 9, 1, tzinfo=timezone.utc),
            "lifecycle_created_at": datetime(2026, 8, 1, tzinfo=timezone.utc),
            "wall_clock_seconds": 100,
        },
        {
            "tenant_name": "beta",
            "state": "Terminated",
            "deleted_at": datetime(2026, 10, 3, tzinfo=timezone.utc),
            "ended_at": datetime(2026, 10, 3, tzinfo=timezone.utc),
            "lifecycle_created_at": datetime(2026, 9, 30, tzinfo=timezone.utc),
            "wall_clock_seconds": 259200,
        },
    ]

    stats = _aggregate_period_history_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        now=now,
    )

    assert stats["totalRecords"] == 3
    assert stats["activeRecords"] == 1
    # alpha terminated: 1 day; alpha running: Oct 11 -> Oct 12; beta: Sep 30 -> Oct 3 clipped to Oct 1 -> Oct 3
    assert stats["totalWallClockSeconds"] == 86400 + 86400 + 2 * 86400
    assert stats["avgWallClockSeconds"] == int(stats["totalWallClockSeconds"] / 3)
    assert [row["tenant"] for row in stats["tenants"]] == ["alpha", "beta"]
    assert stats["tenants"][0]["activeRecords"] == 1
    assert stats["tenants"][1]["totalRecords"] == 1
    assert stats["tenants"][1]["totalWallClockSeconds"] == 2 * 86400


def test_created_series_counts_utc_day_fills_gaps_and_totals():
    period_from = datetime(2026, 10, 1, tzinfo=timezone.utc)
    period_to = datetime(2026, 10, 4, tzinfo=timezone.utc)
    rows = [
        {
            "tenant_name": "beta",
            "created_at": datetime(2026, 10, 1, 23, 30, tzinfo=timezone.utc),
        },
        {
            "tenant_name": "alpha",
            "created_at": datetime(2026, 10, 1, 1, 0, tzinfo=timezone.utc),
        },
        {
            "tenant_name": "alpha",
            "lifecycle_created_at": datetime(2026, 10, 3, 8, 0, tzinfo=timezone.utc),
        },
        # China morning of Oct 1 is still Sep 30 UTC, outside the window.
        {
            "tenant_name": "alpha",
            "created_at": datetime(2026, 9, 30, 23, 0, tzinfo=timezone.utc),
        },
        # period_to is exclusive.
        {
            "tenant_name": "alpha",
            "created_at": datetime(2026, 10, 4, 0, 0, tzinfo=timezone.utc),
        },
        {"tenant_name": "alpha", "created_at": None},
    ]

    series = _aggregate_created_series(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
    )

    assert series["points"] == ["2026-10-01", "2026-10-02", "2026-10-03"]
    assert series["totals"] == [2, 0, 1]
    assert series["series"] == [
        {"tenant": "alpha", "counts": [1, 0, 1]},
        {"tenant": "beta", "counts": [1, 0, 0]},
    ]


def test_created_series_month_buckets_drop_leading_empty_on_long_span():
    rows = [
        {
            "tenant_name": "tenant-b",
            "created_at": datetime(2026, 9, 2, tzinfo=timezone.utc),
        },
        {
            "tenant_name": "tenant-c",
            "created_at": datetime(2026, 10, 19, 2, 0, tzinfo=timezone.utc),
        },
        {
            "tenant_name": "tenant-c",
            "created_at": datetime(2026, 10, 19, 3, 0, tzinfo=timezone.utc),
        },
    ]

    series = _aggregate_created_series(
        rows,
        period_from=datetime(1970, 1, 1, tzinfo=timezone.utc),
        period_to=datetime(2026, 11, 1, tzinfo=timezone.utc),
        bucket="month",
    )

    assert series["points"][0] == "2026-09"
    assert series["points"][-1] == "2026-10"
    assert series["totals"] == [1, 2]
    assert series["series"][0] == {"tenant": "tenant-c", "counts": [0, 2]}
    assert series["series"][1] == {"tenant": "tenant-b", "counts": [1, 0]}


def test_created_day_bucket_rejects_span_over_120_days():
    try:
        _validate_created_bucket(
            "day",
            datetime(2020, 1, 1, tzinfo=timezone.utc),
            datetime(2026, 1, 1, tzinfo=timezone.utc),
        )
    except ValueError as exc:
        assert "120" in str(exc)
    else:
        raise AssertionError("expected ValueError")
    assert (
        _validate_created_bucket(
            "month",
            datetime(1970, 1, 1, tzinfo=timezone.utc),
            datetime(2026, 11, 1, tzinfo=timezone.utc),
        )
        == "month"
    )


def test_label_stats_groups_by_key_and_skips_rows_missing_it():
    period_from = datetime(2026, 11, 1, tzinfo=timezone.utc)
    period_to = datetime(2026, 11, 4, tzinfo=timezone.utc)
    rows = [
        {
            "created_at": datetime(2026, 11, 1, 2, tzinfo=timezone.utc),
            "metadata": {"team": "platform", "env": "prod"},
        },
        {
            "created_at": datetime(2026, 11, 1, 8, tzinfo=timezone.utc),
            "metadata": {"team": "ml"},
        },
        {
            "created_at": datetime(2026, 11, 3, 1, tzinfo=timezone.utc),
            "metadata": {"team": "platform"},
        },
        {
            "created_at": datetime(2026, 11, 2, 1, tzinfo=timezone.utc),
            "metadata": {"env": "dev"},
        },
        {
            "created_at": datetime(2026, 11, 2, 2, tzinfo=timezone.utc),
            "metadata": {"team": "  "},
        },
        {
            "created_at": datetime(2026, 10, 31, 23, tzinfo=timezone.utc),
            "metadata": {"team": "outside", "stale": "yes"},
        },
        {
            "created_at": datetime(2026, 11, 1, 4, tzinfo=timezone.utc),
            "metadata": {},
            "create_request": {"metadata": {"team": "ml"}},
        },
    ]

    keys_only = _aggregate_label_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
    )
    assert keys_only["keys"] == ["env", "team"]
    assert keys_only["series"] == []
    assert keys_only["points"] == []

    stats = _aggregate_label_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
        label_key="team",
    )
    assert stats["points"] == ["2026-11-01", "2026-11-02", "2026-11-03"]
    assert stats["totals"] == [3, 0, 1]
    assert stats["series"] == [
        {"label": "ml", "counts": [2, 0, 0]},
        {"label": "platform", "counts": [1, 0, 1]},
    ]
    assert stats["truncated"] is False

    narrowed = _aggregate_label_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
        label_key="team",
        label_value="platform",
    )
    assert narrowed["series"] == [{"label": "platform", "counts": [1, 0, 1]}]
    assert narrowed["totals"] == [1, 0, 1]
    assert narrowed["keys"] == ["env", "team"]


def test_label_stats_folds_values_past_the_cap_into_other():
    period_from = datetime(2026, 11, 1, tzinfo=timezone.utc)
    period_to = datetime(2026, 11, 2, tzinfo=timezone.utc)
    rows = [
        {
            "created_at": datetime(2026, 11, 1, tzinfo=timezone.utc),
            "metadata": {"team": f"t{index:02d}"},
        }
        for index in range(51)
    ]
    rows.append(
        {
            "created_at": datetime(2026, 11, 1, tzinfo=timezone.utc),
            "metadata": {"team": "t00"},
        }
    )

    stats = _aggregate_label_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
        label_key="team",
    )

    assert stats["truncated"] is True
    assert len(stats["series"]) == 51
    assert stats["series"][0] == {"label": "t00", "counts": [2]}
    assert stats["series"][-1]["label"] == "其他"
    assert stats["series"][-1]["counts"] == [1]
    assert stats["totals"] == [52]


def test_label_stat_filters_keep_exact_nonblank_text():
    assert _normalize_label_stat_filters(" team ", " ml ") == (" team ", " ml ")
    assert _normalize_label_stat_filters(None, "  ") == (None, None)
    period_from = datetime(2026, 11, 1, tzinfo=timezone.utc)
    period_to = datetime(2026, 11, 2, tzinfo=timezone.utc)
    rows = [
        {
            "created_at": datetime(2026, 11, 1, tzinfo=timezone.utc),
            "metadata": {"team": " prod "},
        },
        {
            "created_at": datetime(2026, 11, 1, 1, tzinfo=timezone.utc),
            "metadata": {"team": "prod"},
        },
    ]
    exact = _aggregate_label_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
        label_key="team",
        label_value=" prod ",
    )
    assert exact["series"] == [{"label": " prod ", "counts": [1]}]
    plain = _aggregate_label_stats(
        rows,
        period_from=period_from,
        period_to=period_to,
        bucket="day",
        label_key="team",
        label_value="prod",
    )
    assert plain["series"] == [{"label": "prod", "counts": [1]}]


def test_label_stat_filters_reject_value_without_key_and_overlong_input():
    try:
        _normalize_label_stat_filters(None, "ml")
    except ValueError as exc:
        assert "labelKey" in str(exc)
    else:
        raise AssertionError("expected ValueError")
    try:
        _normalize_label_stat_filters("k" * 129, None)
    except ValueError as exc:
        assert "128" in str(exc)
    else:
        raise AssertionError("expected ValueError")


def test_explicit_cpu_memory_does_not_invent_defaults():
    assert _explicit_cpu_memory({"cpu_cores": 2, "memory_gi": 4}) == (2.0, 4.0)
    assert _explicit_cpu_memory({"create_request": {"resourceLimits": {"cpu": "500m"}}}) == (0.5, None)
    assert _explicit_cpu_memory({"create_request": {}}) == (None, None)
    assert _explicit_cpu_memory({}) == (None, None)


def test_usage_allocation_maps_blank_tenant_via_namespace(tmp_path, monkeypatch):
    from app.config import Settings
    from app.history import store

    tenants_file = tmp_path / "tenants.toml"
    tenants_file.write_text(
        '[[tenants]]\nname = "alpha"\nnamespace = "ns-alpha"\napi_keys = ["k1"]\n'
        '[[tenants]]\nname = "beta"\nnamespace = "ns-beta"\napi_keys = ["k2"]\n',
        encoding="utf-8",
    )
    settings = Settings(
        tenants_toml_path=str(tenants_file),
        bff_session_secret="x" * 32,
        bff_admin_token="admin-token",
        lifecycle_api_base="http://lifecycle.test/v1",
        bff_history_enabled=True,
    )

    period_from = datetime(2026, 11, 1, 0, 0, tzinfo=timezone.utc)
    period_to = datetime(2026, 11, 1, 2, 0, tzinfo=timezone.utc)
    captured_sql: list[str] = []

    class FakeCursor:
        def fetchall(self):
            return [
                {
                    "sandbox_id": "sb-sdk",
                    "tenant_name": "",
                    "namespace": "ns-alpha",
                    "state": "Terminated",
                    "lifecycle_created_at": datetime(2026, 11, 1, 0, 0, tzinfo=timezone.utc),
                    "first_recorded_at": datetime(2026, 11, 1, 0, 0, tzinfo=timezone.utc),
                    "ended_at": datetime(2026, 11, 1, 1, 0, tzinfo=timezone.utc),
                    "deleted_at": datetime(2026, 11, 1, 1, 0, tzinfo=timezone.utc),
                    "last_seen_at": datetime(2026, 11, 1, 1, 0, tzinfo=timezone.utc),
                    "wall_clock_seconds": 3600.0,
                    "cpu_cores": 2.0,
                    "memory_gi": 4.0,
                    "create_request": None,
                },
                {
                    "sandbox_id": "sb-beta",
                    "tenant_name": "beta",
                    "namespace": "ns-beta",
                    "state": "Terminated",
                    "lifecycle_created_at": datetime(2026, 11, 1, 0, 0, tzinfo=timezone.utc),
                    "first_recorded_at": datetime(2026, 11, 1, 0, 0, tzinfo=timezone.utc),
                    "ended_at": datetime(2026, 11, 1, 1, 0, tzinfo=timezone.utc),
                    "deleted_at": datetime(2026, 11, 1, 1, 0, tzinfo=timezone.utc),
                    "last_seen_at": datetime(2026, 11, 1, 1, 0, tzinfo=timezone.utc),
                    "wall_clock_seconds": 3600.0,
                    "cpu_cores": 2.0,
                    "memory_gi": 4.0,
                    "create_request": None,
                },
            ]

    class FakeConn:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def execute(self, sql, params=()):
            captured_sql.append(sql)
            return FakeCursor()

    class FakePool:
        def connection(self):
            return FakeConn()

    monkeypatch.setattr(store, "_pool", FakePool())

    res = store.usage_allocation(
        settings,
        period_from=period_from,
        period_to=period_to,
        viewer_tenant_only="alpha",
    )
    assert "namespace" in captured_sql[0]
    assert len(res["tenants"]) == 1
    assert res["tenants"][0]["tenant"] == "alpha"
    assert res["tenants"][0]["sandboxCount"] == 1
    assert res["tenants"][0]["sharePercent"]["time"] == 50.0
    assert res["tenants"][0]["sharePercent"]["cpu"] == 50.0
    assert res["tenants"][0]["sharePercent"]["memory"] == 50.0
    assert res["tenants"][0]["sharePercent"]["composite"] == 50.0
    assert res["totals"]["sandboxCount"] == 1

