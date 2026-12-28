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

from functools import lru_cache

from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=".env", env_file_encoding="utf-8", extra="ignore")

    lifecycle_api_base: str = "http://127.0.0.1:8090/v1"
    tenants_toml_path: str
    bff_session_secret: str
    bff_admin_token: str
    bff_cookie_secure: bool = False
    bff_cors_origins: str = "http://localhost:5173"
    bff_http_timeout_seconds: float = 30.0
    # Empty follows LIFECYCLE_API_BASE. Set http or https when execd endpoints omit a scheme.
    bff_execd_protocol: str = ""
    # server: dial LIFECYCLE_API_BASE /sandboxes/{id}/proxy/44772. gateway: dial the public ingress endpoint.
    bff_shell_endpoint_mode: str = "server"
    bff_session_cookie_name: str = "opensandbox_console_session"
    bff_session_max_age_seconds: int = 86400

    # Optional: probe node-agent DaemonSet via in-cluster Kubernetes API + pod /readyz
    bff_k8s_probe_enabled: bool = False
    # Temporary workaround when in-cluster ServiceAccount CA does not match apiserver cert
    bff_k8s_insecure_skip_tls_verify: bool = False
    bff_k8s_system_namespace: str = "opensandbox-system"
    bff_k8s_controller_deployment: str = "opensandbox-controller-manager"
    bff_k8s_ingress_deployment: str = "opensandbox-ingress-gateway"
    bff_k8s_node_agent_namespace: str = "opensandbox-system"
    bff_k8s_node_agent_label_selector: str = "app.kubernetes.io/component=node-agent"
    bff_k8s_node_agent_probe_port: int = 8080

    # Optional: read durable sandbox logs written by node-agent (OSS sink)
    bff_nodeagent_archive_enabled: bool = False
    bff_nodeagent_cluster_id: str = "dev-cluster"
    bff_nodeagent_oss_endpoint: str = ""
    bff_nodeagent_oss_bucket: str = ""
    bff_nodeagent_oss_key_prefix: str = "logs"
    bff_nodeagent_oss_access_key_id: str = ""
    bff_nodeagent_oss_access_key_secret: str = ""
    bff_nodeagent_archive_max_bytes: int = 524_288

    # Optional: sandbox apply history in PostgreSQL (same DB as Server [store]; table sandbox_lifecycle_history)
    bff_history_enabled: bool = False
    bff_history_database_url: str = ""
    # When true, history API reads scan Lifecycle before returning. Default off; the poller does that scan.
    bff_history_reconcile_on_read: bool = False
    # Seconds between history reconcile polls. 0 disables the poller.
    bff_history_reconcile_interval_seconds: int = 600
    # When false, persisted prometheusUrl must resolve to non-RFC1918 targets (BFF_PROMETHEUS_ALLOW_INTERNAL).
    bff_prometheus_allow_internal: bool = True
    # PR1 resource recommendations: env fallback before PR2 platform settings UI/API.
    bff_resource_recommendation_enabled: bool = False
    bff_prometheus_url: str = ""
    # Optional JSON file when history DB is disabled (Admin PATCH persistence)
    bff_platform_settings_path: str = ""
    # Optional Grafana embed defaults (overridable in Admin platform settings)
    bff_grafana_enabled: bool = False
    bff_grafana_base_url: str = ""
    bff_grafana_dashboard_slug: str = "opensandbox-pod-node"
    bff_grafana_dashboard_uid: str = ""
    bff_grafana_refresh: str = "30s"
    bff_grafana_embed_mode: str = "direct"
    bff_grafana_var_namespace: str = "var-namespace"
    bff_grafana_var_pod: str = "var-pod"
    bff_grafana_var_node: str = "var-node"
    bff_grafana_var_datasource: str = "var-DS_PROM"
    bff_grafana_datasource_uid: str = "prometheus"
    bff_grafana_auth_proxy_enabled: bool = False
    bff_grafana_auth_proxy_user_header: str = "X-WEBAUTH-USER"
    bff_grafana_embed_expand_rows: bool = True
    # Optional JSON file for the sandbox image catalog when history DB is disabled
    bff_image_catalog_path: str = ""
    # Repository without a tag. Snapshot images are recorded as <registry>:<namespace>-<sandbox id>.
    bff_snapshot_image_registry: str = ""
    # Pause container image used by node image preheat pods (override in air-gapped clusters).
    bff_preheat_pause_image: str = "registry.k8s.io/pause:3.9"
    # Sandbox image build context drafts (PostgreSQL + OSS; requires BFF_HISTORY_ENABLED)
    bff_image_build_enabled: bool = False
    bff_image_build_max_files: int = 256
    bff_image_build_max_file_bytes: int = 5 * 1024 * 1024
    bff_image_build_max_total_bytes: int = 50 * 1024 * 1024
    bff_image_build_oss_endpoint: str = ""
    bff_image_build_oss_bucket: str = ""
    bff_image_build_oss_key_prefix: str = "console/image-build"
    bff_image_build_oss_access_key_id: str = ""
    bff_image_build_oss_access_key_secret: str = ""
    # In-cluster image builder. Empty disables remote build submission.
    bff_image_builder_base_url: str = ""

    @property
    def cors_origins_list(self) -> list[str]:
        origins = [origin.strip() for origin in self.bff_cors_origins.split(",") if origin.strip()]
        if any(origin == "*" for origin in origins):
            raise ValueError(
                "BFF_CORS_ORIGINS must list explicit origins; '*' is rejected "
                "because session cookies are sent with credentials"
            )
        return origins


@lru_cache
def get_settings() -> Settings:
    return Settings()
