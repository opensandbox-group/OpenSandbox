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

"""Same-origin Grafana reverse proxy helpers.

Grafana stays mounted at its own public root. HTML that passes through the
console is rewritten so the browser loads assets and queries under /api/grafana.
"""

from __future__ import annotations

import json
import re
from typing import Any

PROXY_PREFIX = "/api/grafana"

# Dashboard page, static assets, and the read APIs the embedded UI calls.
# Grafana 11+ loads the dashboard from apis/dashboard.grafana.app, not only /api/dashboards.
_GET_PREFIXES = (
    "d/",
    "public/",
    "avatar/",
    "api/ds/",
    "api/dashboards/",
    "api/annotations/",
    "api/frontend-metrics",
    "api/plugins",
    "api/datasources",
    "api/login/ping",
    "apis/dashboard.grafana.app",
    "apis/folder.grafana.app",
    "apis/folderalpha.grafana.app",
    "apis/preferences.grafana.app",
    "apis/features.grafana.app",
)
_GET_EXACT = frozenset(
    {
        "api/annotations",
        "api/frontend-metrics",
        "api/user",
        "api/user/orgs",
        "api/user/teams",
        "api/user/preferences",
        "api/org",
        "api/org/preferences",
    }
)
# Queries, the metrics beacon, and OpenFeature flag evaluation during boot.
# Writes to dashboards, users, and datasources stay on the public Grafana host.
_POST_PREFIXES = (
    "api/ds/",
    "api/frontend-metrics",
    "apis/features.grafana.app/",
)

_BASE_HREF = re.compile(
    r'(<base\b[^>]*?\bhref\s*=\s*)(["\'])([^"\']*)(\2)',
    re.IGNORECASE,
)
_APP_SUB_URL = re.compile(r'(["\']appSubUrl["\']\s*:\s*["\'])([^"\']*)(["\'])')
_APP_URL = re.compile(r'(["\']appUrl["\']\s*:\s*["\'])([^"\']*)(["\'])')

_DROPPED_RESPONSE_HEADERS = frozenset(
    {
        "transfer-encoding",
        "connection",
        "content-encoding",
        "content-length",
        "set-cookie",
    }
)


_TENANT_DENIED_PREFIXES = (
    "api/datasources",
)


def grafana_proxy_allowed(path: str, method: str) -> bool:
    """Return whether this upstream path may be proxied for an embedded dashboard."""
    verb = method.upper()
    if verb not in {"GET", "HEAD", "POST"}:
        return False
    normalized = path.strip("/")
    if not normalized or "\\" in normalized:
        return False
    parts = normalized.split("/")
    if any(part in {"", ".", ".."} for part in parts):
        return False
    if verb == "POST":
        return _matches(normalized, _POST_PREFIXES)
    return normalized in _GET_EXACT or _matches(normalized, _GET_PREFIXES)


_HOST_RE = re.compile(r"^[A-Za-z0-9.-]+(?::\d{1,5})?$")
_ALWAYS_STRIPPED_AUTH_HEADERS = frozenset(
    {
        "x-webauth-user",
        "x-grafana-org-id",
        "x-forwarded-user",
        "remote-user",
    }
)
_STRIPPED_AUTH_HEADER_PREFIXES = (
    "x-webauth-",
    "x-grafana-",
    "x-forwarded-",
    "x-jwt-",
    "remote-",
)
_PROMQL_AGGREGATORS = frozenset(
    {
        "sum",
        "min",
        "max",
        "avg",
        "group",
        "stddev",
        "stdvar",
        "count",
        "count_values",
        "bottomk",
        "topk",
        "quantile",
        "limitk",
        "limit_ratio",
    }
)
_PROMQL_LABEL_CLAUSE_KEYWORDS = frozenset(
    {
        "by",
        "without",
        "on",
        "ignoring",
        "group_left",
        "group_right",
    }
)
_PROMQL_KEYWORDS = frozenset(
    {
        "and",
        "or",
        "unless",
        "bool",
        "offset",
        "atan2",
        "inf",
        "nan",
    }
    | _PROMQL_LABEL_CLAUSE_KEYWORDS
)
_PROMQL_MATCHER_OPS = frozenset({"=", "!=", "=~", "!~"})


def grafana_proxy_allowed_for_role(path: str, method: str, role: str) -> bool:
    """Tighten proxy paths for tenant sessions (no datasource enumeration; narrow POST)."""
    if not grafana_proxy_allowed(path, method):
        return False
    if role == "admin":
        return True
    normalized = path.strip("/")
    verb = method.upper()
    for prefix in _TENANT_DENIED_PREFIXES:
        if normalized == prefix or normalized.startswith(f"{prefix}/"):
            return False
    if verb in ("GET", "HEAD") and (normalized == "api/ds" or normalized.startswith("api/ds/")):
        return False
    if verb == "POST":
        return (
            normalized == "api/ds/query"
            or normalized.startswith("api/ds/query/")
            or normalized == "api/frontend-metrics"
            or normalized.startswith("api/frontend-metrics/")
            or normalized.startswith("apis/features.grafana.app/")
        )
    return True


def strip_incoming_auth_proxy_headers(headers: dict[str, str], settings_header: str) -> dict[str, str]:
    """Drop spoofed Grafana auth-proxy and JWT headers regardless of casing."""
    blocked = set(_ALWAYS_STRIPPED_AUTH_HEADERS)
    if settings_header.strip():
        blocked.add(settings_header.strip().lower())
    return {
        key: value
        for key, value in headers.items()
        if (lower := key.lower()) not in blocked
        and not lower.startswith(_STRIPPED_AUTH_HEADER_PREFIXES)
    }


def _tokenize_promql(expr: str) -> list[tuple[str, str]] | None:
    """Tokenize PromQL into (kind, value) pairs, rejecting comments and invalid literals."""
    tokens: list[tuple[str, str]] = []
    n = len(expr)
    i = 0
    while i < n:
        ch = expr[i]
        if ch.isspace():
            i += 1
            continue
        if ch == "#":
            return None
        if ch in ('"', "'"):
            quote = ch
            i += 1
            chars: list[str] = []
            closed = False
            while i < n:
                cur = expr[i]
                if cur == "\\":
                    i += 1
                    if i >= n:
                        return None
                    esc = expr[i]
                    chars.append({"n": "\n", "t": "\t", "r": "\r"}.get(esc, esc))
                    i += 1
                    continue
                if cur == quote:
                    closed = True
                    i += 1
                    break
                chars.append(cur)
                i += 1
            if not closed:
                return None
            tokens.append(("STRING", "".join(chars)))
            continue
        if ch == "`":
            end = expr.find("`", i + 1)
            if end == -1:
                return None
            tokens.append(("STRING", expr[i + 1 : end]))
            i = end + 1
            continue
        if ch in "{}()[],":
            tokens.append((ch, ch))
            i += 1
            continue
        if expr[i : i + 2] in ("=~", "!~", "!=", "==", "<=", ">="):
            tokens.append(("OP", expr[i : i + 2]))
            i += 2
            continue
        if ch in "=<>+-*/%^@":
            tokens.append(("OP", ch))
            i += 1
            continue
        if ch.isdigit() or (ch == "." and i + 1 < n and expr[i + 1].isdigit()):
            j = i + 1
            while j < n and (expr[j].isalnum() or expr[j] in "._+-"):
                # Stop +/- unless immediately after scientific exponent e/E.
                if expr[j] in "+-" and expr[j - 1] not in "eE":
                    break
                j += 1
            tokens.append(("NUMBER", expr[i:j]))
            i = j
            continue
        if ch.isalpha() or ch in "_:":
            j = i + 1
            while j < n and (expr[j].isalnum() or expr[j] in "_:"):
                j += 1
            tokens.append(("IDENT", expr[i:j]))
            i = j
            continue
        return None
    return tokens


def _validate_selector_tokens(tokens: list[tuple[str, str]], start: int, ns: str) -> int | None:
    """Validate a ``{...}`` matcher block starting at ``start``; return next index or None."""
    n = len(tokens)
    i = start + 1
    has_exact_ns = False
    while i < n and tokens[i][0] != "}":
        if i + 2 >= n:
            return None
        lbl_kind, lbl_val = tokens[i]
        op_kind, op_val = tokens[i + 1]
        val_kind, val_str = tokens[i + 2]
        if lbl_kind != "IDENT" or op_kind != "OP" or op_val not in _PROMQL_MATCHER_OPS or val_kind != "STRING":
            return None
        if lbl_val == "namespace":
            if op_val != "=" or val_str != ns:
                return None
            has_exact_ns = True
        i += 3
        if i < n and tokens[i][0] == ",":
            i += 1
        elif i < n and tokens[i][0] != "}":
            return None
    if i >= n or tokens[i][0] != "}" or not has_exact_ns:
        return None
    return i + 1


def _promql_scoped_to_namespace(expr: str, ns: str) -> bool:
    """Ensure every vector selector in a PromQL expression is scoped to ``namespace="<ns>"``."""
    tokens = _tokenize_promql(expr)
    if not tokens:
        return False

    selector_count = 0
    n = len(tokens)
    i = 0
    while i < n:
        kind, val = tokens[i]
        if kind == "{":
            next_i = _validate_selector_tokens(tokens, i, ns)
            if next_i is None:
                return False
            selector_count += 1
            i = next_i
            continue
        if kind == "IDENT":
            lower = val.lower()
            next_tok = tokens[i + 1] if i + 1 < n else None
            if lower in _PROMQL_LABEL_CLAUSE_KEYWORDS:
                i += 1
                if i < n and tokens[i][0] == "(":
                    i += 1
                    while i < n and tokens[i][0] != ")":
                        if tokens[i][0] not in ("IDENT", ","):
                            return False
                        i += 1
                    if i >= n:
                        return False
                    i += 1
                continue
            if lower in _PROMQL_KEYWORDS:
                i += 1
                continue
            if lower in _PROMQL_AGGREGATORS and next_tok is not None and (
                next_tok[0] == "(" or (next_tok[0] == "IDENT" and next_tok[1].lower() in ("by", "without"))
            ):
                i += 1
                continue
            if next_tok is not None and next_tok[0] == "(":
                i += 1
                continue
            if next_tok is not None and next_tok[0] == "{":
                next_i = _validate_selector_tokens(tokens, i + 1, ns)
                if next_i is None:
                    return False
                selector_count += 1
                i = next_i
                continue
            # Bare metric selector without {namespace="<ns>"}.
            return False
        i += 1

    return selector_count > 0


def tenant_grafana_ds_query_allowed(body: bytes, namespace: str) -> bool:
    """Require every query in /api/ds/query to be a PromQL expr scoped to ``namespace``."""
    ns = namespace.strip()
    if not ns:
        return False
    try:
        payload = json.loads(body)
    except json.JSONDecodeError:
        return False
    if not isinstance(payload, dict):
        return False
    queries = payload.get("queries")
    if not isinstance(queries, list) or not queries:
        return False
    for q in queries:
        if not isinstance(q, dict):
            return False
        if q.get("rawSql") or q.get("rawQuery"):
            return False
        expr = q.get("expr")
        if not isinstance(expr, str) or not expr.strip():
            return False
        if not _promql_scoped_to_namespace(expr, ns):
            return False
    return True


def grafana_app_url(headers: dict[str, str]) -> str:
    """Absolute console URL for Grafana boot data, or the path when the host is unknown/invalid."""
    lowered = {k.lower(): v for k, v in headers.items()}
    proto = lowered.get("x-forwarded-proto", "").split(",")[0].strip().lower()
    host = (lowered.get("x-forwarded-host") or lowered.get("host") or "").split(",")[0].strip()
    if proto in {"http", "https"} and host and _HOST_RE.fullmatch(host):
        return f"{proto}://{host}{PROXY_PREFIX}/"
    return f"{PROXY_PREFIX}/"


def rewrite_grafana_payload(
    content: bytes,
    content_type: str | None,
    *,
    upstream_base: str,
    app_url: str,
) -> bytes:
    """Point embedded Grafana HTML (and JSON links) at the console proxy prefix."""
    ctype = (content_type or "").split(";")[0].strip().lower()
    upstream = upstream_base.rstrip("/")
    app = app_url if app_url.endswith("/") else f"{app_url}/"
    if ctype == "text/html":
        text = content.decode("utf-8", errors="replace")
        if upstream:
            text = text.replace(f"{upstream}/", app)
            text = text.replace(upstream, app.rstrip("/"))
        text = _BASE_HREF.sub(rf"\1\2{PROXY_PREFIX}/\4", text)
        text = _APP_SUB_URL.sub(rf"\1{PROXY_PREFIX}\3", text)
        text = _APP_URL.sub(rf"\1{app}\3", text)
        return text.encode("utf-8")
    if ctype == "application/json" and upstream:
        text = content.decode("utf-8", errors="replace")
        text = text.replace(f"{upstream}/", app).replace(upstream, app.rstrip("/"))
        return text.encode("utf-8")
    return content


def rewrite_grafana_location(location: str, upstream_base: str) -> str:
    """Keep redirects inside the console proxy. Grafana's public host is left unchanged."""
    value = location.strip()
    upstream = upstream_base.rstrip("/")
    if upstream and value.startswith(upstream):
        value = value[len(upstream) :] or "/"
    if value.startswith("/") and not (value == PROXY_PREFIX or value.startswith(f"{PROXY_PREFIX}/")):
        return f"{PROXY_PREFIX}{value}"
    return location


def grafana_response_headers(headers: list[tuple[str, str]], upstream_base: str) -> dict[str, str]:
    """Drop hop-by-hop and session headers. Rewrite relative redirects onto the proxy."""
    filtered: dict[str, str] = {}
    for key, value in headers:
        if key.lower() in _DROPPED_RESPONSE_HEADERS:
            continue
        if key.lower() == "location":
            value = rewrite_grafana_location(value, upstream_base)
        filtered[key] = value
    return filtered


def _matches(path: str, prefixes: tuple[str, ...]) -> bool:
    for prefix in prefixes:
        if prefix.endswith("/"):
            if path.startswith(prefix):
                return True
            continue
        if path == prefix or path.startswith(f"{prefix}/"):
            return True
    return False
