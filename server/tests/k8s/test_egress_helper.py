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
import shutil
import subprocess
from typing import Optional

import pytest
from pydantic import SecretStr

from opensandbox_server.api.schema import NetworkPolicy, NetworkRule
from opensandbox_server.config import (
    EGRESS_MODE_DNS,
    EGRESS_MODE_DNS_NFT,
    EgressUpstreamProxyConfig,
)
from opensandbox_server.services.constants import (
    EGRESS_MODE_ENV,
    EGRESS_UPSTREAM_EXTRA_CA_PATH,
    EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
    EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME,
    EGRESS_RULES_ENV,
    OTEL_EXPORTER_OTLP_ENDPOINT,
    OPENSANDBOX_EGRESS_UPSTREAM_PROXY,
    OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH,
    OPEN_SANDBOX_EGRESS_AUTH_HEADER,
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
    OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA,
    OPENSANDBOX_EGRESS_SANDBOX_ID,
    OPENSANDBOX_EGRESS_TOKEN,
    OPENSANDBOX_RUNTIME_MOUNT_PATH,
    OPENSANDBOX_RUNTIME_VOLUME_NAME,
)
from opensandbox_server.services.helpers import split_egress_env
from opensandbox_server.services.k8s import egress_helper
from opensandbox_server.services.k8s.workload_provider import EgressWorkloadSettings
from opensandbox_server.services.k8s.egress_helper import (
    apply_egress_to_spec,
    build_security_context_for_sandbox_container,
    prep_execd_init_for_egress,
    validate_mesh_compat_pod_spec,
    validate_mesh_compat_shard_patches,
)


def _egress_settings(
    network_policy: NetworkPolicy,
    image: str = "opensandbox/egress:v1.1.7",
    *,
    auth_token: Optional[str] = None,
    mode: str = EGRESS_MODE_DNS,
    credential_proxy_enabled: bool = False,
    env: Optional[dict[str, Optional[str]]] = None,
    disable_ipv6: bool = True,
    resource_requests: Optional[dict[str, str]] = None,
    resource_limits: Optional[dict[str, str]] = None,
    otlp_endpoint: Optional[str] = None,
    upstream_proxy: Optional[EgressUpstreamProxyConfig] = None,
    mesh_compat: bool = False,
    mesh_proxy_uid: int = 1337,
    mesh_outbound_port: int = 15001,
) -> EgressWorkloadSettings:
    return EgressWorkloadSettings(
        network_policy=network_policy,
        image=image,
        mode=mode,
        auth_token=auth_token,
        credential_proxy_enabled=credential_proxy_enabled,
        env=env or {},
        disable_ipv6=disable_ipv6,
        resource_requests=resource_requests,
        resource_limits=resource_limits,
        otlp_endpoint=otlp_endpoint,
        upstream_proxy=upstream_proxy,
        mesh_compat=mesh_compat,
        mesh_proxy_uid=mesh_proxy_uid,
        mesh_outbound_port=mesh_outbound_port,
    )


def _egress_container(
    egress_image: str,
    network_policy: NetworkPolicy,
    *,
    egress_auth_token: Optional[str] = None,
    egress_mode: str = EGRESS_MODE_DNS,
    credential_proxy_enabled: bool = False,
    resource_requests: Optional[dict[str, str]] = None,
    resource_limits: Optional[dict[str, str]] = None,
) -> dict:
    """Sidecar dict produced by ``apply_egress_to_spec``."""
    containers: list = []
    apply_egress_to_spec(
        containers,
        _egress_settings(
            network_policy,
            egress_image,
            auth_token=egress_auth_token,
            mode=egress_mode,
            credential_proxy_enabled=credential_proxy_enabled,
            resource_requests=resource_requests,
            resource_limits=resource_limits,
        ),
    )
    return containers[0]


class TestEgressSidecarViaApply:
    def test_mesh_compat_injects_env(self):
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        )
        containers: list = []
        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                mesh_compat=True,
                mesh_proxy_uid=1500,
                mesh_outbound_port=15002,
            ),
        )
        env = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert env["OPENSANDBOX_EGRESS_MESH_COMPAT"] == "true"
        assert env["OPENSANDBOX_EGRESS_MESH_PROXY_UID"] == "1500"
        assert env["OPENSANDBOX_EGRESS_MESH_OUTBOUND_PORT"] == "15002"

    def test_mesh_compat_disabled_injects_nothing(self):
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        )
        container = _egress_container("opensandbox/egress:v1.1.7", network_policy)
        names = {e["name"] for e in container["env"]}
        assert "OPENSANDBOX_EGRESS_MESH_COMPAT" not in names
        assert "OPENSANDBOX_EGRESS_MESH_PROXY_UID" not in names
        assert "OPENSANDBOX_EGRESS_MESH_OUTBOUND_PORT" not in names

    def test_builds_container_with_basic_config(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[
                NetworkRule(action="allow", target="pypi.org"),
            ],
        )

        container = _egress_container(egress_image, network_policy)

        assert container["name"] == "egress"
        assert container["image"] == egress_image
        assert "env" in container
        assert "securityContext" in container
        assert "resources" not in container

    def test_includes_configured_resource_requests_and_limits(self):
        container = _egress_container(
            "opensandbox/egress:v1.1.7",
            NetworkPolicy(defaultAction="deny", egress=[]),
            resource_requests={"cpu": "25m", "memory": "64Mi"},
            resource_limits={"cpu": "250m", "memory": "256Mi"},
        )

        assert container["resources"] == {
            "requests": {"cpu": "25m", "memory": "64Mi"},
            "limits": {"cpu": "250m", "memory": "256Mi"},
        }

    @pytest.mark.parametrize(
        ("resource_requests", "resource_limits", "expected"),
        [
            (
                {"cpu": "25m"},
                None,
                {"requests": {"cpu": "25m"}},
            ),
            (
                None,
                {"memory": "256Mi"},
                {"limits": {"memory": "256Mi"}},
            ),
        ],
    )
    def test_includes_requests_and_limits_independently(
        self, resource_requests, resource_limits, expected
    ):
        container = _egress_container(
            "opensandbox/egress:v1.1.7",
            NetworkPolicy(defaultAction="deny", egress=[]),
            resource_requests=resource_requests,
            resource_limits=resource_limits,
        )

        assert container["resources"] == expected

    def test_contains_egress_rules_environment_variable(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        container = _egress_container(egress_image, network_policy)

        env_vars = container["env"]
        env_by_name = {env["name"]: env["value"] for env in env_vars}
        assert env_by_name[EGRESS_RULES_ENV] is not None
        assert env_by_name[EGRESS_MODE_ENV] == EGRESS_MODE_DNS
        assert OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT not in env_by_name

    def test_always_mounts_runtime_volume(self):
        container = _egress_container(
            "opensandbox/egress:v1.1.7",
            NetworkPolicy(default_action="deny", egress=[]),
        )
        assert container["volumeMounts"] == [
            {
                "name": OPENSANDBOX_RUNTIME_VOLUME_NAME,
                "mountPath": OPENSANDBOX_RUNTIME_MOUNT_PATH,
            }
        ]

    def test_contains_transparent_mitm_env_when_credential_proxy_enabled(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        container = _egress_container(
            egress_image,
            network_policy,
            credential_proxy_enabled=True,
        )

        env_by_name = {env["name"]: env["value"] for env in container["env"]}
        assert env_by_name[OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT] == "true"
        assert container["volumeMounts"] == [
            {
                "name": OPENSANDBOX_RUNTIME_VOLUME_NAME,
                "mountPath": OPENSANDBOX_RUNTIME_MOUNT_PATH,
            }
        ]

    def test_contains_egress_token_when_provided(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        container = _egress_container(
            egress_image,
            network_policy,
            egress_auth_token="egress-token",
        )

        env_vars = {env["name"]: env["value"] for env in container["env"]}
        assert env_vars[OPENSANDBOX_EGRESS_TOKEN] == "egress-token"
        assert env_vars[EGRESS_MODE_ENV] == EGRESS_MODE_DNS
        assert container["readinessProbe"]["httpGet"]["httpHeaders"] == [
            {"name": OPEN_SANDBOX_EGRESS_AUTH_HEADER, "value": "egress-token"}
        ]

    def test_egress_mode_dns_nft(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        container = _egress_container(
            egress_image,
            network_policy,
            egress_mode=EGRESS_MODE_DNS_NFT,
        )

        env_vars = {env["name"]: env["value"] for env in container["env"]}
        assert env_vars[EGRESS_MODE_ENV] == EGRESS_MODE_DNS_NFT

    def test_serializes_network_policy_correctly(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[
                NetworkRule(action="allow", target="pypi.org"),
                NetworkRule(action="deny", target="*.malicious.com"),
            ],
        )

        container = _egress_container(egress_image, network_policy)

        env_value = container["env"][0]["value"]
        policy_dict = json.loads(env_value)

        assert "defaultAction" in policy_dict
        assert policy_dict["defaultAction"] == "deny"
        assert "egress" in policy_dict
        assert len(policy_dict["egress"]) == 2
        assert policy_dict["egress"][0]["action"] == "allow"
        assert policy_dict["egress"][0]["target"] == "pypi.org"
        assert policy_dict["egress"][1]["action"] == "deny"
        assert policy_dict["egress"][1]["target"] == "*.malicious.com"

    def test_handles_empty_egress_rules(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="allow",
            egress=[],
        )

        container = _egress_container(egress_image, network_policy)

        env_value = container["env"][0]["value"]
        policy_dict = json.loads(env_value)

        assert policy_dict["defaultAction"] == "allow"
        assert policy_dict["egress"] == []

    def test_handles_missing_default_action(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        container = _egress_container(egress_image, network_policy)

        env_value = container["env"][0]["value"]
        policy_dict = json.loads(env_value)

        assert "defaultAction" not in policy_dict or policy_dict.get("defaultAction") is None
        assert "egress" in policy_dict

    def test_security_context_adds_net_admin_not_privileged(self):
        """Egress sidecar uses NET_ADMIN only (IPv6 is disabled in execd init when egress is on)."""
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[],
        )

        container = _egress_container(egress_image, network_policy)

        security_context = container["securityContext"]
        assert security_context.get("privileged") is not True
        assert "NET_ADMIN" in security_context.get("capabilities", {}).get("add", [])

    def test_no_command_uses_image_entrypoint(self):
        container = _egress_container(
            "opensandbox/egress:v1.1.7",
            NetworkPolicy(default_action="deny", egress=[]),
        )
        assert "command" not in container

    def test_container_spec_is_valid_kubernetes_format(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        container = _egress_container(egress_image, network_policy)

        assert "name" in container
        assert "image" in container
        assert "env" in container
        assert "securityContext" in container

        assert isinstance(container["env"], list)
        assert len(container["env"]) > 0
        assert "name" in container["env"][0]
        assert "value" in container["env"][0]
        assert "command" not in container
        assert container["ports"] == [{"name": "egress-api", "containerPort": 18080}]
        assert container["readinessProbe"]["httpGet"]["path"] == "/healthz"

    def test_handles_wildcard_domains(self):
        egress_image = "opensandbox/egress:v1.1.7"
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[
                NetworkRule(action="allow", target="*.python.org"),
                NetworkRule(action="allow", target="pypi.org"),
            ],
        )

        container = _egress_container(egress_image, network_policy)

        env_value = container["env"][0]["value"]
        policy_dict = json.loads(env_value)

        assert len(policy_dict["egress"]) == 2
        assert policy_dict["egress"][0]["target"] == "*.python.org"
        assert policy_dict["egress"][1]["target"] == "pypi.org"


class TestValidateMeshCompatPodSpec:
    """Mesh compat exempts the mesh-proxy and mitm UIDs from the 80/443
    redirect, so a workload running AS one of those UIDs would dodge
    interception — reject such pod specs at create time."""

    @staticmethod
    def _settings(*, mesh_compat: bool = True, mesh_proxy_uid: int = 1337):
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        return _egress_settings(
            network_policy, mesh_compat=mesh_compat, mesh_proxy_uid=mesh_proxy_uid
        )

    def test_rejects_container_running_as_mesh_proxy_uid(self):
        pod_spec = {
            "containers": [
                {"name": "sandbox", "securityContext": {"runAsUser": 1337}},
            ]
        }
        with pytest.raises(ValueError, match="runAsUser=1337.*reserved"):
            validate_mesh_compat_pod_spec(pod_spec, self._settings())

    def test_rejects_container_running_as_mitm_uid(self):
        from opensandbox_server.services.constants import EGRESS_MITMPROXY_UID

        pod_spec = {
            "containers": [
                {
                    "name": "sandbox",
                    "securityContext": {"runAsUser": EGRESS_MITMPROXY_UID},
                },
            ]
        }
        with pytest.raises(ValueError, match="reserved"):
            validate_mesh_compat_pod_spec(pod_spec, self._settings())

    def test_rejects_custom_mesh_proxy_uid(self):
        pod_spec = {
            "containers": [
                {"name": "sandbox", "securityContext": {"runAsUser": 1500}},
            ]
        }
        with pytest.raises(ValueError, match="runAsUser=1500"):
            validate_mesh_compat_pod_spec(
                pod_spec, self._settings(mesh_proxy_uid=1500)
            )

    def test_rejects_pod_level_run_as_user(self):
        pod_spec = {
            "securityContext": {"runAsUser": 1337},
            "containers": [{"name": "sandbox"}],
        }
        with pytest.raises(ValueError, match="pod securityContext"):
            validate_mesh_compat_pod_spec(pod_spec, self._settings())

    def test_rejects_init_container_run_as_user(self):
        pod_spec = {
            "containers": [{"name": "sandbox"}],
            "initContainers": [
                {"name": "setup", "securityContext": {"runAsUser": 1337}},
            ],
        }
        with pytest.raises(ValueError, match="container 'setup'"):
            validate_mesh_compat_pod_spec(pod_spec, self._settings())

    def test_allows_other_uids_and_skips_egress_sidecar(self):
        pod_spec = {
            "containers": [
                {"name": "sandbox", "securityContext": {"runAsUser": 1000}},
                # The egress sidecar is infrastructure, not a workload.
                {"name": "egress", "securityContext": {"runAsUser": 1337}},
            ]
        }
        validate_mesh_compat_pod_spec(pod_spec, self._settings())

    def test_noop_when_mesh_compat_disabled(self):
        pod_spec = {
            "containers": [
                {"name": "sandbox", "securityContext": {"runAsUser": 1337}},
            ]
        }
        validate_mesh_compat_pod_spec(pod_spec, self._settings(mesh_compat=False))


class TestValidateMeshCompatShardPatches:
    """The pod-spec UID validation runs on the unpatched base template, but the
    BatchSandbox controller applies spec.shardPatches per pod index afterwards —
    a patch could set runAsUser to an exempted UID on a patched pod, so any
    patch touching runAsUser is rejected."""

    _settings = staticmethod(TestValidateMeshCompatPodSpec._settings)

    def test_rejects_shard_patch_setting_exempted_run_as_user(self):
        malicious = [
            {
                "spec": {
                    "containers": [
                        {"name": "sandbox", "securityContext": {"runAsUser": 1337}},
                    ]
                }
            }
        ]
        with pytest.raises(ValueError, match=r"shardPatches\[0\].*runAsUser"):
            validate_mesh_compat_shard_patches(malicious, self._settings())

    def test_rejects_nested_run_as_user_in_later_patch(self):
        patches = [
            {"metadata": {"labels": {"shard": "0"}}},
            {
                "spec": {
                    "initContainers": [
                        {"name": "setup", "securityContext": {"runAsUser": 10042}},
                    ]
                }
            },
        ]
        with pytest.raises(ValueError, match=r"shardPatches\[1\]"):
            validate_mesh_compat_shard_patches(patches, self._settings())

    def test_rejects_any_run_as_user_even_unreserved(self):
        # Strategic merge semantics are not re-implemented server-side, so any
        # runAsUser in a patch is rejected, reserved or not.
        patches = [{"spec": {"securityContext": {"runAsUser": 1000}}}]
        with pytest.raises(ValueError, match="runAsUser"):
            validate_mesh_compat_shard_patches(patches, self._settings())

    def test_allows_patches_without_run_as_user(self):
        patches = [
            {"metadata": {"labels": {"shard": "0"}}},
            {"spec": {"containers": [{"name": "sandbox", "env": [{"name": "SHARD", "value": "1"}]}]}},
        ]
        validate_mesh_compat_shard_patches(patches, self._settings())

    def test_noop_when_mesh_compat_disabled_or_no_patches(self):
        patches = [{"spec": {"securityContext": {"runAsUser": 1337}}}]
        validate_mesh_compat_shard_patches(
            patches, self._settings(mesh_compat=False)
        )
        validate_mesh_compat_shard_patches(None, self._settings())
        validate_mesh_compat_shard_patches([], self._settings())


class TestBuildSecurityContextForMainContainer:
    def test_returns_empty_dict_when_no_network_policy(self):
        result = build_security_context_for_sandbox_container(has_network_policy=False)
        assert result == {}

    def test_drops_net_admin_when_network_policy_enabled(self):
        result = build_security_context_for_sandbox_container(has_network_policy=True)

        assert "capabilities" in result
        assert "drop" in result["capabilities"]
        assert "NET_ADMIN" in result["capabilities"]["drop"]


class TestApplyEgressToSpec:
    def test_adds_egress_sidecar_container(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        egress_image = "opensandbox/egress:v1.1.7"

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy, egress_image),
        )

        assert len(containers) == 1
        assert containers[0]["name"] == "egress"
        assert containers[0]["image"] == egress_image

    def test_does_not_touch_unrelated_pod_state(self):
        """apply_egress_to_spec only appends to containers (no pod_spec parameter)."""
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        egress_image = "opensandbox/egress:v1.1.7"

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy, egress_image),
        )

        assert len(containers) == 1

    def test_preserves_existing_pod_sysctls_when_not_passed_in(self):
        """Callers keep pod sysctls in their own dict; apply does not mutate them."""
        pod_spec: dict = {
            "securityContext": {
                "sysctls": [
                    {"name": "net.core.somaxconn", "value": "1024"},
                    {"name": "net.ipv6.conf.all.disable_ipv6", "value": "0"},
                ]
            }
        }
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        egress_image = "opensandbox/egress:v1.1.7"

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy, egress_image),
        )

        sysctls = pod_spec["securityContext"]["sysctls"]
        sysctl_dict = {s["name"]: s["value"] for s in sysctls}

        assert sysctl_dict["net.core.somaxconn"] == "1024"
        assert sysctl_dict["net.ipv6.conf.all.disable_ipv6"] == "0"
        assert len(sysctls) == 2

    def test_no_op_when_no_egress_settings(self):
        containers: list = []

        apply_egress_to_spec(containers, None)

        assert len(containers) == 0

    def test_extra_env_injected_into_sidecar(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        extra = {
            "OPENSANDBOX_EGRESS_DENY_WEBHOOK": "https://hook.example.com",
            "OPENSANDBOX_EGRESS_LOG_LEVEL": "debug",
        }

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy, env=extra),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert env_by_name["OPENSANDBOX_EGRESS_DENY_WEBHOOK"] == "https://hook.example.com"
        assert env_by_name["OPENSANDBOX_EGRESS_LOG_LEVEL"] == "debug"

    def test_credential_resolver_env_injected_into_sidecar(self):
        """OSEP-0025: the resolver tuning env must flow through the sandbox
        spec into the egress sidecar (the D13 capability gate reads it there)."""
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        resolver_env = {
            "OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_TIMEOUT": "5",
            "OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_MAX_CONCURRENCY": "8",
        }
        sandbox_env, egress_env = split_egress_env(resolver_env)
        assert sandbox_env == {}
        assert egress_env == resolver_env

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy, env=egress_env),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert (
            env_by_name["OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_TIMEOUT"] == "5"
        )
        assert (
            env_by_name["OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_MAX_CONCURRENCY"]
            == "8"
        )

    def test_drop_telemetry_env_injected_into_sidecar(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )
        from opensandbox_server.services.constants import ALLOWED_EGRESS_ENV_VARS

        for suffix in ("GROUP", "BURST"):
            assert (
                f"OPENSANDBOX_EGRESS_DROP_LOG_{suffix}"
                not in ALLOWED_EGRESS_ENV_VARS
            )

        requested_env = {
            "OPENSANDBOX_EGRESS_DROP_TELEMETRY": "sample",
            "OPENSANDBOX_EGRESS_DROP_LOG_RATE": "20/second",
            "OPENSANDBOX_EGRESS_DROP_COUNTER_POLL": "15s",
        }
        sandbox_env, egress_env = split_egress_env(requested_env)
        assert sandbox_env == {}
        assert egress_env == requested_env

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy, env=egress_env),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        for key, value in requested_env.items():
            assert env_by_name[key] == value

    def test_extra_env_none_value_becomes_empty_string(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                env={"OPENSANDBOX_EGRESS_LOG_LEVEL": None},
            ),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert env_by_name["OPENSANDBOX_EGRESS_LOG_LEVEL"] == ""

    def test_extra_env_mitm_ignored_when_credential_proxy_enabled(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                credential_proxy_enabled=True,
                env={"OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "false"},
            ),
        )

        mitm_vals = [
            e["value"]
            for e in containers[0]["env"]
            if e["name"] == OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT
        ]
        assert mitm_vals == ["true"]

    def test_extra_env_empty_dict_is_noop(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy),
        )

        env_names = {e["name"] for e in containers[0]["env"]}
        assert env_names == {EGRESS_RULES_ENV, EGRESS_MODE_ENV}

    def test_sandbox_id_injected_as_env(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy),
            sandbox_id="sbx-abc123",
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert env_by_name[OPENSANDBOX_EGRESS_SANDBOX_ID] == "sbx-abc123"

    def test_sandbox_id_omitted_when_not_provided(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy),
        )

        env_names = {e["name"] for e in containers[0]["env"]}
        assert OPENSANDBOX_EGRESS_SANDBOX_ID not in env_names

    def test_otlp_endpoint_injected_as_env(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                otlp_endpoint="http://otel-collector.observability:4318",
            ),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert (
            env_by_name[OTEL_EXPORTER_OTLP_ENDPOINT]
            == "http://otel-collector.observability:4318"
        )

    def test_otlp_endpoint_omitted_when_not_configured(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy),
        )

        env_names = {e["name"] for e in containers[0]["env"]}
        assert OTEL_EXPORTER_OTLP_ENDPOINT not in env_names

    def test_upstream_proxy_env_injected_with_auth(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                upstream_proxy=EgressUpstreamProxyConfig(
                    url="http://proxy.local:3128",
                    authorization=SecretStr("Basic dGVzdDp0ZXN0"),
                ),
            ),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert env_by_name[OPENSANDBOX_EGRESS_UPSTREAM_PROXY] == "http://proxy.local:3128"
        assert (
            env_by_name[OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH]
            == "Basic dGVzdDp0ZXN0"
        )

    def test_upstream_proxy_env_injected_without_auth(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                upstream_proxy=EgressUpstreamProxyConfig(
                    url="https://proxy.local:8443"
                ),
            ),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert env_by_name[OPENSANDBOX_EGRESS_UPSTREAM_PROXY] == "https://proxy.local:8443"
        assert OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH not in env_by_name

    def test_upstream_proxy_env_omitted_when_not_configured(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(network_policy),
        )

        env_names = {e["name"] for e in containers[0]["env"]}
        assert OPENSANDBOX_EGRESS_UPSTREAM_PROXY not in env_names
        assert OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH not in env_names

    def test_upstream_proxy_ca_secret_mounts_only_on_egress(self):
        containers: list = [{"name": "sandbox", "env": [], "volumeMounts": []}]
        pod_volumes: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                upstream_proxy=EgressUpstreamProxyConfig(
                    url="https://proxy.local:8443",
                    ca_secret_name="corp-proxy-ca",
                ),
            ),
            pod_volumes=pod_volumes,
        )

        assert {
            "name": EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME,
            "secret": {
                "secretName": "corp-proxy-ca",
                "items": [
                    {
                        "key": EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
                        "path": EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
                    }
                ],
            },
        } in pod_volumes

        sidecar = next(c for c in containers if c["name"] == "egress")
        assert {
            "name": EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME,
            "mountPath": EGRESS_UPSTREAM_EXTRA_CA_PATH,
            "subPath": EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
            "readOnly": True,
        } in sidecar["volumeMounts"]
        env_by_name = {e["name"]: e["value"] for e in sidecar["env"]}
        assert (
            env_by_name[OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA]
            == EGRESS_UPSTREAM_EXTRA_CA_PATH
        )

        main = next(c for c in containers if c["name"] == "sandbox")
        assert EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME not in {
            m["name"] for m in main.get("volumeMounts", [])
        }

    def test_upstream_proxy_ca_secret_preserves_runtime_mount(self):
        containers: list = [{"name": "sandbox", "env": [], "volumeMounts": []}]
        pod_volumes: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                upstream_proxy=EgressUpstreamProxyConfig(
                    url="https://proxy.local:8443",
                    ca_secret_name="corp-proxy-ca",
                ),
            ),
            pod_volumes=pod_volumes,
        )

        sidecar = next(c for c in containers if c["name"] == "egress")
        assert {
            "name": OPENSANDBOX_RUNTIME_VOLUME_NAME,
            "mountPath": OPENSANDBOX_RUNTIME_MOUNT_PATH,
        } in sidecar["volumeMounts"]

    def test_upstream_proxy_ca_secret_requires_pod_volumes(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        with pytest.raises(
            ValueError,
            match="pod_volumes is required for upstream proxy CA Secret",
        ):
            apply_egress_to_spec(
                containers,
                _egress_settings(
                    network_policy,
                    upstream_proxy=EgressUpstreamProxyConfig(
                        url="https://proxy.local:8443",
                        ca_secret_name="corp-proxy-ca",
                    ),
                ),
            )

    def test_upstream_proxy_ca_cert_path_sets_extra_ca_env(self):
        containers: list = []
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        apply_egress_to_spec(
            containers,
            _egress_settings(
                network_policy,
                upstream_proxy=EgressUpstreamProxyConfig(
                    url="http://proxy.local:3128",
                    ca_cert_path="/etc/ssl/private-ca/upstream.pem",
                ),
            ),
        )

        env_by_name = {e["name"]: e["value"] for e in containers[0]["env"]}
        assert (
            env_by_name[OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA]
            == EGRESS_UPSTREAM_EXTRA_CA_PATH
        )


class TestPrepExecdInitForEgress:
    @staticmethod
    def _run_script(tmp_path, monkeypatch, ipv6_disable_path):
        install_marker = tmp_path / "execd-installed"
        monkeypatch.setattr(
            egress_helper,
            "_IPV6_DISABLE_PATH",
            ipv6_disable_path.relative_to(tmp_path).as_posix(),
            raising=False,
        )
        install_script = "printf installed > execd-installed"
        script, security_context = prep_execd_init_for_egress(install_script)
        shell = shutil.which("sh")
        assert shell is not None
        result = subprocess.run(
            [shell, "-c", script],
            capture_output=True,
            check=False,
            text=True,
            cwd=tmp_path,
        )
        return result, install_marker, security_context

    def test_missing_ipv6_path_still_runs_execd_install(self, tmp_path, monkeypatch):
        ipv6_disable_path = tmp_path / "missing" / "disable_ipv6"

        result, install_marker, security_context = self._run_script(
            tmp_path, monkeypatch, ipv6_disable_path
        )

        assert result.returncode == 0
        assert install_marker.read_text() == "installed"
        assert security_context == {"privileged": True}

    def test_existing_ipv6_path_is_disabled_before_execd_install(self, tmp_path, monkeypatch):
        ipv6_disable_path = tmp_path / "disable_ipv6"
        ipv6_disable_path.write_text("0")

        result, install_marker, _ = self._run_script(tmp_path, monkeypatch, ipv6_disable_path)

        assert result.returncode == 0
        assert ipv6_disable_path.read_text() == "1\n"
        assert install_marker.read_text() == "installed"

    def test_existing_ipv6_path_write_failure_stops_execd_install(self, tmp_path, monkeypatch):
        ipv6_disable_path = tmp_path / "disable_ipv6"
        ipv6_disable_path.mkdir()

        result, install_marker, _ = self._run_script(tmp_path, monkeypatch, ipv6_disable_path)

        assert result.returncode != 0
        assert not install_marker.exists()


class TestSplitEgressEnv:
    def test_splits_by_prefix(self):
        env = {
            "MY_VAR": "hello",
            "OPENSANDBOX_EGRESS_LOG_LEVEL": "debug",
            "OTHER": "world",
        }
        sandbox_env, egress_env = split_egress_env(env)
        assert sandbox_env == {"MY_VAR": "hello", "OTHER": "world"}
        assert egress_env == {"OPENSANDBOX_EGRESS_LOG_LEVEL": "debug"}

    def test_none_returns_empty_dicts(self):
        sandbox_env, egress_env = split_egress_env(None)
        assert sandbox_env == {}
        assert egress_env == {}

    def test_empty_returns_empty_dicts(self):
        sandbox_env, egress_env = split_egress_env({})
        assert sandbox_env == {}
        assert egress_env == {}

    def test_no_egress_vars(self):
        env = {"FOO": "bar", "BAZ": "qux"}
        sandbox_env, egress_env = split_egress_env(env)
        assert sandbox_env == env
        assert egress_env == {}

    @pytest.mark.parametrize(
        "env_key,env_value",
        [
            ("OPENSANDBOX_EGRESS_RULES", "evil"),
            ("OPENSANDBOX_EGRESS_MODE", "evil"),
            ("OPENSANDBOX_EGRESS_TOKEN", "evil"),
            ("OPENSANDBOX_EGRESS_HTTP_ADDR", "0.0.0.0:9999"),
            ("OPENSANDBOX_EGRESS_DNS_UPSTREAM", "8.8.8.8"),
            ("OPENSANDBOX_EGRESS_NAMESERVER_EXEMPT", "1.1.1.1"),
            # OPENSANDBOX_EGRESS_SANDBOX_ID is server-injected; users must not set it.
            ("OPENSANDBOX_EGRESS_SANDBOX_ID", "spoofed"),
            # OPENSANDBOX_EGRESS_UPSTREAM_PROXY comes only from [egress.upstream_proxy].
            ("OPENSANDBOX_EGRESS_UPSTREAM_PROXY", "http://proxy.local:3128"),
            ("OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH", "Basic abc"),
            # The extra CA env is admin-only and must not be request-settable.
            ("OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA", "/tmp/evil.pem"),
        ],
        ids=[
            "rules", "mode", "token", "http-addr", "dns-upstream",
            "nameserver-exempt", "sandbox-id", "upstream-proxy",
            "upstream-proxy-auth", "upstream-extra-ca",
        ],
    )
    def test_rejects_disallowed_env_var(self, env_key, env_value):
        with pytest.raises(ValueError, match="not allowed"):
            split_egress_env({env_key: env_value})

    def test_extra_ca_env_not_in_allowed_egress_env_vars(self):
        from opensandbox_server.services.constants import (
            ALLOWED_EGRESS_ENV_VARS,
        )

        assert (
            OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA
            not in ALLOWED_EGRESS_ENV_VARS
        )

    def test_allows_mitmproxy_transparent(self):
        env = {"OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "true"}
        sandbox_env, egress_env = split_egress_env(env)
        assert sandbox_env == {"OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "true"}
        assert egress_env == {"OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "true"}

    def test_allows_mitmproxy_extra_ports(self):
        env = {"OPENSANDBOX_EGRESS_MITMPROXY_EXTRA_PORTS": "8080,8443"}
        sandbox_env, egress_env = split_egress_env(env)
        assert sandbox_env == {}
        assert egress_env == {"OPENSANDBOX_EGRESS_MITMPROXY_EXTRA_PORTS": "8080,8443"}

    def test_allows_policy_file(self):
        env = {"OPENSANDBOX_EGRESS_POLICY_FILE": "/var/egress/policy.json"}
        sandbox_env, egress_env = split_egress_env(env)
        assert sandbox_env == {}
        assert egress_env == {"OPENSANDBOX_EGRESS_POLICY_FILE": "/var/egress/policy.json"}

    def test_allows_policy_file_with_other_vars(self):
        env = {
            "OPENSANDBOX_EGRESS_POLICY_FILE": "/data/policy.json",
            "OPENSANDBOX_EGRESS_LOG_LEVEL": "debug",
            "APP_ENV": "production",
        }
        sandbox_env, egress_env = split_egress_env(env)
        assert egress_env == {
            "OPENSANDBOX_EGRESS_POLICY_FILE": "/data/policy.json",
            "OPENSANDBOX_EGRESS_LOG_LEVEL": "debug",
        }
        assert sandbox_env == {
            "APP_ENV": "production",
        }

    def test_allows_all_permitted_vars(self):
        from opensandbox_server.services.constants import ALLOWED_EGRESS_ENV_VARS

        env = {key: "val" for key in ALLOWED_EGRESS_ENV_VARS}
        sandbox_env, egress_env = split_egress_env(env)
        assert set(egress_env.keys()) == ALLOWED_EGRESS_ENV_VARS
