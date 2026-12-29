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

from app.grafana_proxy import (
    grafana_app_url,
    grafana_proxy_allowed,
    grafana_proxy_allowed_for_role,
    grafana_response_headers,
    rewrite_grafana_location,
    rewrite_grafana_payload,
    strip_incoming_auth_proxy_headers,
    tenant_grafana_ds_query_allowed,
)

_UPSTREAM = "http://grafana.grafana:3000"
_APP = "https://console.example.com/api/grafana/"


def test_allows_dashboard_assets_and_queries():
    assert grafana_proxy_allowed("d/opensandbox-pod-node/711161a", "GET")
    assert grafana_proxy_allowed("public/build/runtime.js", "GET")
    assert grafana_proxy_allowed("api/dashboards/uid/711161a", "GET")
    assert grafana_proxy_allowed("api/annotations", "GET")
    assert grafana_proxy_allowed("api/user/orgs", "GET")
    assert grafana_proxy_allowed("api/ds/query", "POST")
    assert grafana_proxy_allowed("api/frontend-metrics", "POST")
    assert grafana_proxy_allowed(
        "apis/dashboard.grafana.app/v2beta1/namespaces/default/dashboards/opensandbox-pod-node/dto",
        "GET",
    )
    assert grafana_proxy_allowed("apis/dashboard.grafana.app/", "GET")
    assert grafana_proxy_allowed("api/plugins/grafana-metricsdrilldown-app/settings", "GET")
    assert grafana_proxy_allowed("public/plugins/grafana-lokiexplore-app/module.js", "GET")
    assert grafana_proxy_allowed("api/login/ping", "GET")
    assert grafana_proxy_allowed("api/datasources/uid/prometheus", "GET")
    assert grafana_proxy_allowed(
        "apis/preferences.grafana.app/v1/namespaces/default/preferences/merged",
        "GET",
    )
    assert grafana_proxy_allowed(
        "apis/features.grafana.app/v0alpha1/namespaces/default/ofrep/v1/evaluate/flags",
        "POST",
    )


def test_rejects_admin_writes_and_traversal():
    assert not grafana_proxy_allowed("api/admin/users", "GET")
    assert not grafana_proxy_allowed("api/datasources", "POST")
    assert not grafana_proxy_allowed("api/plugins/grafana-lokiexplore-app/install", "POST")
    assert not grafana_proxy_allowed("apis/dashboard.grafana.app/v2beta1/namespaces/default/dashboards/x", "POST")
    assert not grafana_proxy_allowed("api/users", "GET")
    assert not grafana_proxy_allowed("api/org/users", "GET")
    assert not grafana_proxy_allowed("api/dashboards/uid/711161a", "POST")
    assert not grafana_proxy_allowed("public/../api/admin", "GET")
    assert not grafana_proxy_allowed("login", "GET")


def test_tenant_proxy_denies_datasource_enumeration():
    assert not grafana_proxy_allowed_for_role("api/datasources", "GET", "tenant")
    assert not grafana_proxy_allowed_for_role("api/datasources/uid/prometheus", "GET", "tenant")
    assert not grafana_proxy_allowed_for_role("api/ds/query", "GET", "tenant")
    assert grafana_proxy_allowed_for_role("api/datasources/uid/prometheus", "GET", "admin")
    assert grafana_proxy_allowed_for_role("d/opensandbox-pod-node/abc", "GET", "tenant")
    assert grafana_proxy_allowed_for_role("api/ds/query", "POST", "tenant")
    assert not grafana_proxy_allowed_for_role("api/plugins/foo/install", "POST", "tenant")


def test_tenant_ds_query_blocks_comment_and_cross_namespace_bypass():
    assert tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"rate(container_cpu_usage_seconds_total{namespace=\\"ns-a\\",pod=\\"p1\\"}[1m])"}]}',
        "ns-a",
    )
    # Comment bypass attempt
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"up{namespace=\\"ns-b\\"} # namespace=\\"ns-a\\""}]}',
        "ns-a",
    )
    # Multi-selector / OR bypass attempt
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"up{namespace=\\"ns-b\\"} or up{namespace=\\"ns-a\\"}"}]}',
        "ns-a",
    )
    # Non-PromQL rawSql query
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"up{namespace=\\"ns-a\\"}","rawSql":"SELECT 1"}]}',
        "ns-a",
    )


def test_grafana_app_url_rejects_malicious_host_header():
    assert grafana_app_url({"x-forwarded-proto": "https", "x-forwarded-host": 'evil.com"</script><script>alert(1)</script>'}) == "/api/grafana/"
    assert grafana_app_url({"x-forwarded-proto": "https", "x-forwarded-host": "console.example.com:8443"}) == "https://console.example.com:8443/api/grafana/"


def test_rewrite_html_points_assets_at_console_proxy():
    html = b"""
    <base href="/" />
    <script>
      window.grafanaBootData = {"settings":{"appUrl":"https://grafana.example.com/","appSubUrl":""}};
    </script>
    """
    rewritten = rewrite_grafana_payload(
        html,
        "text/html; charset=UTF-8",
        upstream_base=_UPSTREAM,
        app_url=_APP,
    ).decode()
    assert '<base href="/api/grafana/"' in rewritten
    assert '"appSubUrl":"/api/grafana"' in rewritten
    assert '"appUrl":"https://console.example.com/api/grafana/"' in rewritten
    assert "grafana.example.com" not in rewritten.split("appUrl", 1)[1][:80]


def test_rewrite_html_replaces_incluster_upstream_links():
    html = b'<a href="http://grafana.grafana:3000/d/opensandbox-pod-node/711161a">'
    rewritten = rewrite_grafana_payload(
        html,
        "text/html",
        upstream_base=_UPSTREAM,
        app_url=_APP,
    ).decode()
    assert "http://grafana.grafana:3000" not in rewritten
    assert "https://console.example.com/api/grafana/d/opensandbox-pod-node/711161a" in rewritten


def test_rewrite_json_links_and_leaves_javascript_alone():
    body = b'{"url":"http://grafana.grafana:3000/d/abc"}'
    rewritten = rewrite_grafana_payload(
        body,
        "application/json",
        upstream_base=_UPSTREAM,
        app_url=_APP,
    )
    assert rewritten == b'{"url":"https://console.example.com/api/grafana/d/abc"}'
    script = b'var x = "http://grafana.grafana:3000/public/build/app.js";'
    assert (
        rewrite_grafana_payload(script, "application/javascript", upstream_base=_UPSTREAM, app_url=_APP)
        == script
    )


def test_location_and_session_cookie_stay_off_the_console_response():
    assert rewrite_grafana_location("/login", _UPSTREAM) == "/api/grafana/login"
    assert (
        rewrite_grafana_location("http://grafana.grafana:3000/d/abc", _UPSTREAM)
        == "/api/grafana/d/abc"
    )
    headers = grafana_response_headers(
        [
            ("Content-Type", "text/html"),
            ("Set-Cookie", "grafana_session=secret"),
            ("Content-Length", "10"),
            ("Location", "/d/abc"),
        ],
        _UPSTREAM,
    )
    assert "set-cookie" not in {k.lower() for k in headers}
    assert "content-length" not in {k.lower() for k in headers}
    assert headers["Location"] == "/api/grafana/d/abc"


def test_app_url_uses_forwarded_https_host():
    url = grafana_app_url(
        {"X-Forwarded-Proto": "https", "Host": "console.example.com"},
    )
    assert url == "https://console.example.com/api/grafana/"


def test_strip_incoming_auth_proxy_headers_is_case_insensitive():
    headers = {
        "x-webauth-user": "attacker",
        "X-WEBAUTH-USER": "attacker",
        "X-WEBAUTH-ROLE": "Admin",
        "X-WEBAUTH-GROUPS": "admins",
        "X-WEBAUTH-NAME": "Admin",
        "X-WEBAUTH-EMAIL": "admin@example.com",
        "X-JWT-Assertion": "eyJhbGciOiJIUzI1NiJ9.e30.sig",
        "X-Grafana-User": "admin",
        "X-Forwarded-Groups": "admins",
        "Remote-Groups": "admins",
        "accept": "application/json",
    }
    stripped = strip_incoming_auth_proxy_headers(headers, "X-WEBAUTH-USER")
    assert stripped == {"accept": "application/json"}


def test_tenant_grafana_ds_query_requires_namespace():
    allowed = b'{"queries":[{"expr":"up{namespace=\\"ns-acme\\"}"}]}'
    denied = b'{"queries":[{"expr":"up{namespace=\\"other\\"}"}]}'
    assert tenant_grafana_ds_query_allowed(allowed, "ns-acme")
    assert not tenant_grafana_ds_query_allowed(denied, "ns-acme")


def test_tenant_ds_query_blocks_bare_selectors_and_string_literal_spoofing():
    # Bare vector selector combined with a dummy scoped selector
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"container_cpu_usage_seconds_total or up{namespace=\\"ns-a\\"}"}]}',
        "ns-a",
    )
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"sum(rate(container_cpu_usage_seconds_total[5m])) by (namespace, pod) or up{namespace=\\"ns-a\\"}"}]}',
        "ns-a",
    )
    # Single-quoted and backtick string literal spoofing
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"kube_pod_info{pod!=\'namespace=\\"ns-a\\"\'}"}]}',
        "ns-a",
    )
    assert not tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"label_replace(kube_pod_info, \\"x\\", `{namespace=\\"ns-a\\"}`, \\"pod\\", \\".*\\")"}]}',
        "ns-a",
    )
    # Valid complex PromQL queries with aggregation modifiers and quotes
    assert tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"sum by (pod) (rate(container_cpu_usage_seconds_total{namespace=\\"ns-a\\", pod=~\\"sbx-.*\\"}[5m]))"}]}',
        "ns-a",
    )
    assert tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"histogram_quantile(0.95, sum(rate(http_duration_bucket{namespace=\\"ns-a\\"}[5m])) by (le))"}]}',
        "ns-a",
    )
    assert tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"up{namespace=\'ns-a\'}"}]}',
        "ns-a",
    )
    assert tenant_grafana_ds_query_allowed(
        b'{"queries":[{"expr":"up{namespace=`ns-a`}"}]}',
        "ns-a",
    )