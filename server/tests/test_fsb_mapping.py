# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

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

import base64
from datetime import datetime, timezone
import hashlib
import json
import secrets

import pytest

from opensandbox_server.api.schema import (
    CredentialProxyConfig,
    ImageSpec,
    LifecycleHook,
    NetworkPolicy,
    NetworkRule,
    PlatformSpec,
    RenewalPolicy,
    ResourceLimits,
    ResourceRequests,
    SandboxLifecycle,
    Volume,
)
from opensandbox_server.config import ExecdConfig
from opensandbox_server.services.execd_auth import ExecdTokenManager
from opensandbox_server.services.fast_sandbox.create_mapping import (
    UnsupportedFieldError,
    map_create_request,
    map_template_create_request,
    resolve_pool_ref,
)
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.status_mapping import map_reason, map_state

NOW = datetime(2026, 8, 18, 12, 0, 0, tzinfo=timezone.utc)
EXPECTED_EXPIRY = int(NOW.timestamp()) + 3600


def _host_volume():
    from opensandbox_server.api.schema import Host

    return Volume(name="data", host=Host(path="/tmp/data"), mountPath="/data")


def _auth():
    from opensandbox_server.api.schema import ImageAuth

    return ImageAuth(username="u", password="p")


def _base_request(**overrides):
    from opensandbox_server.api.schema import CreateSandboxRequest

    payload = {
        "image": ImageSpec(uri="python:3.11"),
        "entrypoint": ["python", "-m", "http.server"],
        "timeout": 3600,
        "resource_limits": ResourceLimits(root={"cpu": "500m"}),
    }
    payload.update(overrides)
    return CreateSandboxRequest(**payload)


def test_map_create_request_maps_core_fields():
    request = _base_request(
        env={"PYTHONUNBUFFERED": "1"},
        metadata={"team": "agents"},
        extensions={"poolRef": "ml-pool"},
    )

    create = map_create_request(request, "sbx-1", "ns-1", now=NOW)

    assert create.request_id == "sbx-1"
    assert create.namespace == "ns-1"
    assert create.image == "python:3.11"
    assert create.command == ["python", "-m", "http.server"]
    assert create.envs["PYTHONUNBUFFERED"] == "1"
    assert create.metadata["team"] == "agents"
    assert create.pool_ref == "ml-pool"
    assert create.expires_at_unix_seconds == EXPECTED_EXPIRY
    assert create.completion == pb2.CREATE_COMPLETION_READY


def test_map_create_request_defaults_pool_ref():
    request = _base_request()
    create = map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert create.pool_ref == "default-pool"


def test_create_includes_network_policy_in_atomic_intent():
    policy = NetworkPolicy(egress=[NetworkRule(action=" Allow ", target=" *.example.com ")])
    create = map_create_request(_base_request(network_policy=policy), "sbx-1", "ns-1", now=NOW)
    assert len(create.action_bindings) == 1
    assert create.action_bindings[0].handler == "egress"
    assert json.loads(create.action_bindings[0].input) == {
        "defaultAction": "deny",
        "egress": [{"action": "allow", "target": "*.example.com"}],
    }


@pytest.mark.parametrize(
    "target",
    [None, "", "  ", " 10.0.0.5 ", "10.0.0.0/24", "2001:db8::5", "2001:db8::/64"],
)
def test_create_preserves_port_scopes_in_egress_binding(target):
    policy = NetworkPolicy(
        defaultAction=" Allow ",
        egress=[NetworkRule(action=" Deny ", target=target, ports=[65535, 1, 443])],
    )
    create = map_create_request(_base_request(network_policy=policy), "sbx-1", "ns-1", now=NOW)

    assert len(create.action_bindings) == 1
    assert create.action_bindings[0].handler == "egress"
    assert json.loads(create.action_bindings[0].input) == {
        "defaultAction": "allow",
        "egress": [{"action": "deny", "target": (target or "").strip(), "ports": [65535, 1, 443]}],
    }


def test_map_create_request_strips_pool_ref():
    blank = map_create_request(
        _base_request(extensions={"poolRef": "   "}), "sbx-1", "ns-1", now=NOW
    )
    assert blank.pool_ref == "default-pool"

    padded = map_create_request(
        _base_request(extensions={"poolRef": " ml-pool "}), "sbx-1", "ns-1", now=NOW
    )
    assert padded.pool_ref == "ml-pool"


@pytest.mark.parametrize(
    "extensions,expected",
    [
        (None, "default-pool"),
        ({"poolRef": "   "}, "default-pool"),
        ({"poolRef": " ml-pool "}, "ml-pool"),
    ],
)
def test_resolve_pool_ref_selects_the_pool_the_create_targets(extensions, expected):
    """The pool snapshot is read for exactly the pool either mapping forwards."""
    request = _base_request(extensions=extensions)

    assert resolve_pool_ref(request, "default-pool") == expected
    assert map_create_request(request, "sbx-1", "ns-1", now=NOW).pool_ref == expected
    assert _map_template(_template_request(extensions=extensions)).pool_ref == expected


@pytest.mark.parametrize(
    "field_name,payload",
    [
        ("platform", {"platform": PlatformSpec(os="linux", arch="amd64")}),
        (
            "resourceRequests",
            {"resource_requests": ResourceRequests(root={"cpu": "1"})},
        ),
        ("volumes", {"volumes": [_host_volume()]}),
        (
            "lifecycle",
            {
                "lifecycle": SandboxLifecycle(
                    preStart=LifecycleHook(command=["true"]),
                )
            },
        ),
        (
            "lifecycle.renewalPolicy",
            {
                "lifecycle": SandboxLifecycle(
                    renewalPolicy=RenewalPolicy(extendSeconds=300),
                )
            },
        ),
    ],
)
def test_map_create_request_rejects_unsupported_fields(field_name, payload):
    request = _base_request(**payload)
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert exc_info.value.field == field_name


def test_map_create_request_rejects_host_and_ossfs_even_on_volume_enabled_pool():
    from opensandbox_server.api.schema import OSSFS
    from opensandbox_server.services.constants import SandboxErrorCodes

    for vol in (
        _host_volume(),
        Volume(
            name="oss-data",
            ossfs=OSSFS(
                bucket="my-bucket",
                endpoint="oss-cn-hangzhou.aliyuncs.com",
                accessKeyId="ak",
                accessKeySecret="sk",
            ),
            mountPath="/oss",
        ),
    ):
        with pytest.raises(UnsupportedFieldError) as exc_info:
            map_create_request(
                _base_request(volumes=[vol]),
                "sbx-1",
                "ns-1",
                now=NOW,
                pool_runtime="firecracker",
                pool_volumes_enabled=True,
            )
        assert exc_info.value.field == "volumes"
        assert exc_info.value.code == SandboxErrorCodes.FSB_UNSUPPORTED


def test_map_create_request_permits_pvc_on_volume_enabled_firecracker_pool():
    from opensandbox_server.api.schema import PVC

    vol = Volume(
        name="workspace",
        pvc=PVC(claimName="ws-claim", storage="2Gi", storageClass="fsb-blk"),
        mountPath="/workspace",
    )
    create = map_create_request(
        _base_request(volumes=[vol]),
        "sbx-1",
        "ns-1",
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
    )
    assert len(create.volumes) == 1
    assert create.volumes[0].claim_name == "ws-claim"
    assert create.volumes[0].cache_mode == pb2.VOLUME_CACHE_UNSAFE


def test_map_create_request_accepts_credential_proxy_ignored():
    """OSEP-0022: credentialProxy no longer rejects the fsb create; the vault
    is not carried at create time and rides the relay after creation."""
    request = _base_request(
        credential_proxy=CredentialProxyConfig(enabled=True),
        network_policy=NetworkPolicy(egress=[NetworkRule(action="allow", target="a.com")]),
    )
    create = map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert create.request_id == "sbx-1"
    assert len(create.action_bindings) == 1
    assert create.action_bindings[0].handler == "egress"


def test_map_create_request_accepts_idle_policy_only_lifecycle():
    """idlePolicy is control-plane state; the mapping ignores it, the service persists it."""
    from opensandbox_server.api.schema import IdlePolicy

    request = _base_request(
        lifecycle=SandboxLifecycle(
            idlePolicy=IdlePolicy(idle_timeout_seconds=300, on_idle="pause"),
        )
    )
    create = map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert create.request_id == "sbx-1"


def test_map_create_request_rejects_image_auth():
    request = _base_request(image=ImageSpec(uri="private/reg:1", auth=_auth()))
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert exc_info.value.field == "image.auth"


def test_map_create_request_rejects_missing_image_even_with_pool_ref():
    request = _base_request(image=None, extensions={"poolRef": "ml-pool"})
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert exc_info.value.field == "image"


def test_map_create_request_rejects_null_timeout():
    request = _base_request(timeout=None)
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert exc_info.value.field == "timeout"


def test_map_create_request_rejects_null_env_value():
    request = _base_request(env={"EMPTY": None})
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert exc_info.value.field == "env"


def test_map_create_request_rejects_unknown_extension_key():
    request = _base_request(extensions={"bootstrap.execd.isolation": "per-slot"})
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert "extensions" in exc_info.value.field


@pytest.mark.parametrize(
    "metadata",
    [
        {"team.io/project": "agents"},  # dots and slashes are not DNS labels
        {"Team": "agents"},  # uppercase is not a DNS label
        {"a" * 64: "v"},  # key too long
        {"ok-key": "bad value!"},  # value with spaces
        {"ok-key": "v" * 64},  # value too long
    ],
)
def test_map_create_request_rejects_non_label_metadata(metadata):
    request = _base_request(metadata=metadata)
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert exc_info.value.field == "metadata"


def test_map_create_request_accepts_label_compliant_metadata():
    request = _base_request(
        metadata={"team": "agents", "region-us-east-1": "prod"},
        env={"K": "v"},
    )
    create = map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert create.metadata["team"] == "agents"
    assert create.metadata["region-us-east-1"] == "prod"


def test_map_create_request_reuses_absolute_expiry_on_remap():
    first = map_create_request(_base_request(), "sbx-1", "ns-1", now=NOW)
    retry = map_create_request(
        _base_request(),
        "sbx-1",
        "ns-1",
        now=datetime(2026, 8, 18, 13, 0, 0, tzinfo=timezone.utc),
        expires_at_unix_seconds=first.expires_at_unix_seconds,
    )
    assert retry.expires_at_unix_seconds == first.expires_at_unix_seconds == EXPECTED_EXPIRY


def test_map_create_request_sets_secure_access_annotation_and_execd_verifier():
    request = _base_request(secure_access=True)
    create = map_create_request(
        request,
        "fsb-sec-1",
        "ns-1",
        now=NOW,
        secure_access_key_id="k",
        execd_access_token_verifier="sha256:v1:nonce:0123456789abcdef",
    )
    assert create.annotations["opensandbox.io/secure-access"] == "v1:k"
    assert create.envs["EXECD_ACCESS_TOKEN"] == "sha256:v1:nonce:0123456789abcdef"

    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "fsb-sec-2", "ns-1", now=NOW)
    assert exc_info.value.field == "secureAccess"

    with pytest.raises(UnsupportedFieldError) as env_exc:
        map_create_request(
            _base_request(env={"EXECD_ACCESS_TOKEN": "forged"}),
            "fsb-sec-3",
            "ns-1",
            now=NOW,
        )
    assert env_exc.value.field == "env"


def test_map_template_create_request_sets_secure_access_annotation():
    request = _template_request(secure_access=True)
    create = _map_template(request, secure_access_key_id="a")
    assert create.annotations["opensandbox.io/secure-access"] == "v1:a"

    with pytest.raises(UnsupportedFieldError) as exc_info:
        _map_template(request)
    assert exc_info.value.field == "secureAccess"


def test_map_create_request_accepts_matching_pool_resources():
    request = _base_request(resource_limits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}))
    create = map_create_request(
        request,
        "sbx-1",
        "ns-1",
        now=NOW,
        pool_resources={"cpu": "500m", "memory": "512Mi", "pids": "256"},
    )
    assert create.image == "python:3.11"


def test_map_create_request_rejects_mismatched_pool_resources():
    request = _base_request(resource_limits=ResourceLimits(root={"cpu": "1"}))
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            request,
            "sbx-1",
            "ns-1",
            now=NOW,
            pool_resources={"cpu": "500m", "memory": "512Mi"},
        )
    assert exc_info.value.field == "resourceLimits"


def test_map_create_request_rejects_undefinted_pool_resource_key():
    request = _base_request(resource_limits=ResourceLimits(root={"gpu": "1"}))
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(request, "sbx-1", "ns-1", now=NOW, pool_resources={"cpu": "500m"})
    assert exc_info.value.field == "resourceLimits"


def test_map_create_request_compares_quantities_canonically():
    # Same quantity expressed differently must not be rejected, including
    # the sub-integer Kubernetes suffixes n/u.
    request = _base_request(resource_limits=ResourceLimits(root={"cpu": "0.5", "memory": "1Gi"}))
    create = map_create_request(
        request,
        "sbx-1",
        "ns-1",
        now=NOW,
        pool_resources={
            "cpu": "500000000n",
            "memory": "1073741824000000u",
            "pids": "256",
        },
    )
    assert create.image == "python:3.11"


def test_map_create_request_skips_pool_check_when_profile_unknown():
    request = _base_request(resource_limits=ResourceLimits(root={"cpu": "1"}))
    create = map_create_request(request, "sbx-1", "ns-1", now=NOW)
    assert create.image == "python:3.11"


def _info(
    *,
    runtime_state=pb2.RUNTIME_STATE_READY,
    data_plane_state=pb2.DATA_PLANE_STATE_READY,
    ready=False,
):
    return pb2.SandboxInfo(
        identity=pb2.SandboxIdentity(uid="uid-1", name="sbx-1", namespace="ns-1"),
        runtime=pb2.RuntimeInfo(state=runtime_state),
        data_plane=pb2.DataPlaneInfo(state=data_plane_state),
        ready=ready,
    )


@pytest.mark.parametrize(
    "runtime,data_plane,ready,expected",
    [
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_READY, True, "Running"),
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_READY, False, "Pending"),
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_PENDING, False, "Pending"),
        (pb2.RUNTIME_STATE_PENDING, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Pending"),
        (pb2.RUNTIME_STATE_CREATING, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Pending"),
        (pb2.RUNTIME_STATE_STOPPING, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Stopping"),
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_DRAINING, False, "Stopping"),
        (pb2.RUNTIME_STATE_STOPPED, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Terminated"),
        (pb2.RUNTIME_STATE_STOPPED, pb2.DATA_PLANE_STATE_DRAINING, False, "Terminated"),
        (pb2.RUNTIME_STATE_FAILED, pb2.DATA_PLANE_STATE_DRAINING, False, "Failed"),
        (pb2.RUNTIME_STATE_FAILED, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Failed"),
        (pb2.RUNTIME_STATE_UNAVAILABLE, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Failed"),
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_FAILED, False, "Failed"),
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_UNAVAILABLE, False, "Failed"),
        (pb2.RUNTIME_STATE_PUBLISHING, pb2.DATA_PLANE_STATE_UNAVAILABLE, False, "Paused"),
        (pb2.RUNTIME_STATE_PUBLISHING, pb2.DATA_PLANE_STATE_FAILED, False, "Paused"),
        (pb2.RUNTIME_STATE_PUBLISHING, pb2.DATA_PLANE_STATE_UNSPECIFIED, False, "Paused"),
        (
            pb2.RUNTIME_STATE_UNSPECIFIED,
            pb2.DATA_PLANE_STATE_UNSPECIFIED,
            False,
            "Pending",
        ),
    ],
)
def test_map_state_matrix(runtime, data_plane, ready, expected):
    assert (
        map_state(_info(runtime_state=runtime, data_plane_state=data_plane, ready=ready))
        == expected
    )


def test_map_state_accounts_for_components_bindings_and_ready_shortcut():
    component_failed = _info(ready=True)
    component_failed.infra_components.add(name="execd", state=pb2.INFRA_COMPONENT_STATE_FAILED)
    explicitly_ready = _info(
        runtime_state=pb2.RUNTIME_STATE_PENDING,
        data_plane_state=pb2.DATA_PLANE_STATE_PENDING,
    )
    explicitly_ready.ready = True

    assert map_state(component_failed) == "Failed"
    assert map_state(explicitly_ready) == "Running"


def test_map_state_transient_binding_failure_with_live_runtime():
    # Bindings (egress policy delivery) report Failed for their whole
    # delivery window and retry; the data plane is Pending/Publishing while
    # the sandbox converges. Mapping that window to Failed tells clients to
    # delete a sandbox whose execd already answers, so a failed binding only
    # fails the aggregate once the data plane left convergence.
    converging_binding_failed = _info(
        runtime_state=pb2.RUNTIME_STATE_CREATING,
        data_plane_state=pb2.DATA_PLANE_STATE_PENDING,
    )
    converging_binding_failed.action_bindings.add(handler="egress", state=pb2.ACTION_STATE_FAILED)
    assert map_state(converging_binding_failed) == "Pending"

    publishing_binding_failed = _info(
        runtime_state=pb2.RUNTIME_STATE_READY,
        data_plane_state=pb2.DATA_PLANE_STATE_PUBLISHING,
    )
    publishing_binding_failed.action_bindings.add(
        handler="egress", state=pb2.ACTION_STATE_FAILED
    )
    assert map_state(publishing_binding_failed) == "Pending"

    # Data plane settled but the binding still failed: a running-time
    # failure of the delivered policy, surfaced as Failed.
    settled_binding_failed = _info(ready=True)
    settled_binding_failed.action_bindings.add(
        handler="egress", state=pb2.ACTION_STATE_FAILED
    )
    assert map_state(settled_binding_failed) == "Failed"


@pytest.mark.parametrize(
    "runtime,data_plane,ready,expected",
    [
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_READY, True, None),
        (pb2.RUNTIME_STATE_PUBLISHING, pb2.DATA_PLANE_STATE_UNAVAILABLE, False, None),
        (pb2.RUNTIME_STATE_UNAVAILABLE, pb2.DATA_PLANE_STATE_READY, False, "RuntimeUnavailable"),
        (pb2.RUNTIME_STATE_READY, pb2.DATA_PLANE_STATE_UNAVAILABLE, False, "DataPlaneUnavailable"),
        (pb2.RUNTIME_STATE_FAILED, pb2.DATA_PLANE_STATE_READY, False, "Failed"),
    ],
)
def test_map_reason(runtime, data_plane, ready, expected):
    assert (
        map_reason(_info(runtime_state=runtime, data_plane_state=data_plane, ready=ready))
        == expected
    )


def _template_request(*, runtime_init: bool = True, **overrides):
    from opensandbox_server.api.schema import CreateSandboxRequest

    payload: dict = {"template_id": "tpl-1", "timeout": 3600}
    if runtime_init:
        payload["extensions"] = {"bootstrap.execd.runtime-init": "enable"}
    payload.update(overrides)
    return CreateSandboxRequest(**payload)


def _map_template(request, **kwargs):
    defaults = dict(
        sandbox_id="sbx-1",
        namespace="ns-1",
        image_ref="oci://reg/t@sha256:" + "a" * 64,
        entrypoint=["tail", "-f", "/dev/null"],
        now=NOW,
    )
    defaults.update(kwargs)
    return map_template_create_request(request, **defaults)


@pytest.fixture
def execd_token_manager(tmp_path):
    key_file = tmp_path / "execd-keys.json"
    key_file.write_text(json.dumps({
        "active": "v1",
        "keys": {"v1": base64.b64encode(secrets.token_bytes(32)).decode("ascii")},
    }), encoding="utf-8")
    return ExecdTokenManager(ExecdConfig(auth_signing_key_file=str(key_file)))


@pytest.mark.parametrize("env", [None, {}, {"APP_ENV": "production", "UNICODE": "环境", "EMPTY": ""}])
def test_map_template_delivers_token_as_runtime_init_after_egress(execd_token_manager, env):
    verifier = execd_token_manager.mint_env_value()
    raw_token = execd_token_manager.resolve_raw_token(verifier)
    algorithm, kid, nonce, digest = verifier.split(":")
    assert (algorithm, kid) == ("sha256", "v1")
    assert nonce
    assert digest == hashlib.sha256(raw_token.encode()).hexdigest()

    create = _map_template(
        _template_request(env=env), execd_access_token_verifier=verifier
    )

    assert [binding.handler for binding in create.action_bindings] == ["egress", "runtime-init"]
    assert json.loads(create.action_bindings[0].input) == {"defaultAction": "allow", "egress": []}
    assert json.loads(create.action_bindings[1].input) == {
        "sandboxId": create.request_id,
        "generation": 1,
        "entrypointPolicy": "keep",
        "preserveRuntimeState": False,
        "envs": env or {},
        "accessTokenVerifier": verifier,
        "accessTokenHash": f"sha256:{digest}",
    }
    assert not create.envs
    assert raw_token.encode() not in create.SerializeToString()
    assert list(create.command) == ["tail", "-f", "/dev/null"]
    assert create.completion == pb2.CREATE_COMPLETION_READY


def test_map_template_delivers_env_as_runtime_init_after_egress():
    env = {"APP_ENV": "production", "QUOTED": "$(echo unsafe)\n\"'\\", "UNICODE": "环境", "EMPTY": ""}
    create = _map_template(_template_request(env=env))

    assert [binding.handler for binding in create.action_bindings] == ["egress", "runtime-init"]
    assert json.loads(create.action_bindings[0].input) == {"defaultAction": "allow", "egress": []}
    assert json.loads(create.action_bindings[1].input) == {
        "sandboxId": create.request_id,
        "generation": 1,
        "entrypointPolicy": "keep",
        "preserveRuntimeState": False,
        "envs": env,
    }
    assert not create.envs
    assert list(create.command) == ["tail", "-f", "/dev/null"]
    assert create.completion == pb2.CREATE_COMPLETION_READY


@pytest.mark.parametrize("env", [None, {}])
def test_map_template_without_env_or_token_initializes_identity(env):
    create = _map_template(_template_request(env=env))
    assert [binding.handler for binding in create.action_bindings] == ["egress", "runtime-init"]
    assert json.loads(create.action_bindings[1].input) == {
        "sandboxId": create.request_id,
        "generation": 1,
        "entrypointPolicy": "keep",
        "preserveRuntimeState": False,
        "envs": {},
    }
    assert not create.envs


@pytest.mark.parametrize("key", [
    "EXECD_ACCESS_TOKEN", "EXECD_INIT", "EXECD_RUNTIME_INIT", "EXECD_INIT_AUTH",
    "EXECD_ISOLATION_CONFIG", "EXECD_LIFECYCLE_CONFIG", "OPENSANDBOX_LIFECYCLE",
    "EXECD_ENVS", "JUPYTER_HOST", "JUPYTER_TOKEN",
])
def test_map_template_rejects_reserved_env_case_insensitively(key):
    with pytest.raises(UnsupportedFieldError, match="reserved"):
        _map_template(_template_request(env={key.lower(): "value"}))


@pytest.mark.parametrize("env", [
    {"A": None}, {"": "x"}, {"A" * 257: "x"}, {"环" * 86: "x"}, {"\ud800": "x"},
    {"A\x00B": "x"}, {"A": "private\x00value"},
    {"PROJECT=REGION": "cn"}, {"OPENSANDBOX_ID=spoofed": "1"}, {"EXECD_ACCESS_TOKEN=fake": "1"},
])
def test_map_template_rejects_invalid_init_env(env):
    with pytest.raises(UnsupportedFieldError, match="env"):
        _map_template(_template_request(env=env))


def test_map_template_allows_equals_in_env_value():
    create = _map_template(_template_request(env={"PROJECT": "region=cn"}))
    payload = json.loads(create.action_bindings[1].input)
    assert payload["envs"] == {"PROJECT": "region=cn"}


@pytest.mark.parametrize("auth_enabled", [False, True])
def test_map_template_runtime_init_input_size_boundary(execd_token_manager, auth_enabled):
    token_kwargs = (
        {"execd_access_token_verifier": execd_token_manager.mint_env_value()}
        if auth_enabled else {}
    )
    empty = _map_template(_template_request(env={"A": ""}), **token_kwargs).action_bindings[1].input
    capacity = 64 * 1024 - len(empty.encode("utf-8"))
    create = _map_template(_template_request(env={"A": "x" * capacity}), **token_kwargs)
    assert len(create.action_bindings[1].input.encode("utf-8")) == 64 * 1024
    with pytest.raises(UnsupportedFieldError, match="64 KiB"):
        _map_template(_template_request(env={"A": "x" * (capacity + 1)}), **token_kwargs)
    with pytest.raises(UnsupportedFieldError, match="64 KiB"):
        _map_template(_template_request(env={"A": "环" * (capacity // 6 + 1)}), **token_kwargs)
    if auth_enabled:
        without_token = _map_template(_template_request(env={"A": "x" * (capacity + 1)}))
        assert len(without_token.action_bindings[1].input.encode("utf-8")) < 64 * 1024


def test_map_template_omits_resources_by_default():
    """Non-ResourceAware pool → field unset, identical to today."""
    create = _map_template(_template_request())
    assert not create.HasField("resources")


def test_map_template_without_runtime_init_extension_uses_legacy_binding():
    create = _map_template(_template_request(runtime_init=False))
    assert [binding.handler for binding in create.action_bindings] == ["egress"]
    assert not create.envs


def test_map_template_empty_env_without_runtime_init_uses_legacy_binding():
    create = _map_template(_template_request(runtime_init=False, env={}))
    assert [binding.handler for binding in create.action_bindings] == ["egress"]
    assert not create.envs


def test_map_template_env_requires_runtime_init_extension():
    with pytest.raises(UnsupportedFieldError, match="bootstrap.execd.runtime-init"):
        _map_template(_template_request(runtime_init=False, env={"APP_ENV": "production"}))


@pytest.mark.parametrize("value", ["", "1", "true", "false", "ENABLE"])
def test_map_template_rejects_invalid_runtime_init_extension(value):
    with pytest.raises(UnsupportedFieldError, match="bootstrap.execd.runtime-init"):
        _map_template(_template_request(extensions={"bootstrap.execd.runtime-init": value}))


def test_map_plain_image_rejects_runtime_init_extension():
    request = _base_request(extensions={"bootstrap.execd.runtime-init": "enable"})
    with pytest.raises(UnsupportedFieldError, match="only supported"):
        map_create_request(request, "sbx-1", "ns-1", now=NOW)


def test_map_template_omits_resources_on_legacy_pool():
    create = _map_template(
        _template_request(),
        template_machine={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=False,
    )
    assert not create.HasField("resources")


def test_map_template_forwards_machine_verbatim_when_gate_passes():
    create = _map_template(
        _template_request(),
        template_machine={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
    )
    assert create.HasField("resources")
    assert create.resources.limits.cpu == "2"
    assert create.resources.limits.memory == "1Gi"


def test_map_template_accepts_sub_integer_quantity_suffixes():
    # Kubernetes quantity grammar allows n/u; the fail-fast parser must not
    # reject a shape fast-sandbox itself would accept.
    create = _map_template(
        _template_request(),
        template_machine={"cpu": "2000000000n", "memory": "1073741824000000u"},
        pool_is_resource_aware=True,
    )
    assert create.resources.limits.cpu == "2000000000n"
    assert create.resources.limits.memory == "1073741824000000u"


def test_map_template_rejects_machine_below_fastpath_minimum():
    with pytest.raises(UnsupportedFieldError, match="10m"):
        _map_template(
            _template_request(),
            template_machine={"cpu": "5m", "memory": "1Gi"},
            pool_is_resource_aware=True,
            )


@pytest.mark.parametrize(
    "machine",
    [None, {}, {"cpu": "abc", "memory": "1Gi"}, {"cpu": "0", "memory": "1Gi"}],
)
def test_map_template_rejects_invalid_machine(machine):
    with pytest.raises(UnsupportedFieldError):
        _map_template(
            _template_request(),
            template_machine=machine,
            pool_is_resource_aware=True,
            )


@pytest.mark.parametrize("auth_enabled", [False, True])
def test_map_template_remap_is_byte_identical_with_same_inputs(execd_token_manager, auth_enabled):
    request = _template_request(env={"APP_ENV": "production"})
    token_kwargs = (
        {"execd_access_token_verifier": execd_token_manager.mint_env_value()}
        if auth_enabled else {}
    )
    first = _map_template(
        request,
        template_machine={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
        **token_kwargs,
    )
    second = _map_template(
        request,
        sandbox_id=first.request_id,
        expires_at_unix_seconds=first.expires_at_unix_seconds,
        template_machine={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
        **token_kwargs,
    )
    assert second.request_id == first.request_id
    assert second.expires_at_unix_seconds == EXPECTED_EXPIRY
    assert second.SerializeToString() == first.SerializeToString()


def _snapshot_restore_request(limits):
    from opensandbox_server.api.schema import CreateSandboxRequest as _Request

    payload = {
        "image": ImageSpec(uri="registry.example.com/fsb/snap-001:index"),
        "entrypoint": ["tail", "-f", "/dev/null"],
        "timeout": 3600,
    }
    if limits is not None:
        payload["resource_limits"] = ResourceLimits(root=limits)
    else:
        # resourceLimits is only optional when poolRef is present.
        payload["extensions"] = {"poolRef": "ml-pool"}
    return _Request(**payload)


def test_map_create_replays_snapshot_limits_when_gate_passes():
    # Pool profile restated (pids, pool-shaped cpu/memory) does not fight the
    # recorded shape: cpu/memory baseline is the recorded limits, pids stays
    # pool-owned.
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi", "pids": "128"})
    create = map_create_request(
        request,
        "sbx-1",
        "ns-1",
        now=NOW,
        pool_resources={"cpu": "1", "memory": "512Mi", "pids": "128"},
        snapshot_limits={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
    )
    assert create.HasField("resources")
    assert create.resources.limits.cpu == "2"
    assert create.resources.limits.memory == "1Gi"


def test_map_create_accepts_matching_snapshot_limits_on_legacy_pool():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi", "pids": "128"})
    create = map_create_request(
        request,
        "sbx-1",
        "ns-1",
        now=NOW,
        pool_resources={"cpu": "1", "memory": "512Mi", "pids": "128"},
        snapshot_limits={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=False,
    )
    assert not create.HasField("resources")


def test_map_create_rejects_snapshot_limit_mismatch():
    request = _snapshot_restore_request({"cpu": "1", "memory": "1Gi"})
    with pytest.raises(UnsupportedFieldError, match="the snapshot's recorded"):
        map_create_request(
            request,
            "sbx-1",
            "ns-1",
            now=NOW,
            snapshot_limits={"cpu": "2", "memory": "1Gi"},
        )


def test_map_create_rejects_pids_mismatched_with_pool_profile():
    # pids is not part of the recorded shape; its baseline stays the pool.
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi", "pids": "64"})
    with pytest.raises(UnsupportedFieldError, match="SandboxPool profile"):
        map_create_request(
            request,
            "sbx-1",
            "ns-1",
            now=NOW,
            pool_resources={"cpu": "1", "memory": "512Mi", "pids": "128"},
            snapshot_limits={"cpu": "2", "memory": "1Gi"},
        )


def test_map_create_rejects_snapshot_restore_key_outside_both_baselines():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi", "gpu": "1"})
    with pytest.raises(UnsupportedFieldError, match="not part of the snapshot"):
        map_create_request(
            request,
            "sbx-1",
            "ns-1",
            now=NOW,
            pool_resources={"cpu": "1", "memory": "512Mi", "pids": "128"},
            snapshot_limits={"cpu": "2", "memory": "1Gi"},
        )


@pytest.mark.parametrize("rootfs_only", [False, True])
@pytest.mark.parametrize("env", [None, {}, {"APP": "override", "EMPTY": "", "UNICODE": "环境"}])
def test_map_snapshot_rebinds_token_and_inherits_env(execd_token_manager, rootfs_only, env):
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_backend = "fsb"
    request._resolved_rootfs_only = rootfs_only
    captured = {"APP": "original", "INHERITED": "source"}
    request._resolved_snapshot_runtime_envs = captured
    request._resolved_snapshot_execd_auth_enabled = True
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    request.env = env
    verifier = execd_token_manager.mint_env_value()
    raw_token = execd_token_manager.resolve_raw_token(verifier)

    create = map_create_request(
        request, "clone-1", "ns-1", now=NOW,
        execd_access_token_verifier=verifier,
        snapshot_limits={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
    )

    assert [binding.handler for binding in create.action_bindings] == ["egress", "runtime-init"]
    assert json.loads(create.action_bindings[1].input) == {
        "sandboxId": "clone-1",
        "generation": 1,
        "entrypointPolicy": "keep",
        "preserveRuntimeState": True,
        "envs": {**captured, **(env or {})},
        "accessTokenHash": "sha256:" + hashlib.sha256(raw_token.encode()).hexdigest(),
        "accessTokenVerifier": verifier,
    }
    assert not create.envs
    assert raw_token.encode() not in create.SerializeToString()
    assert captured == {"APP": "original", "INHERITED": "source"}
    assert request.env == env
    repeated = map_create_request(
        request, "clone-1", "ns-1",
        expires_at_unix_seconds=create.expires_at_unix_seconds,
        execd_access_token_verifier=verifier,
        snapshot_limits={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
    )
    assert repeated.SerializeToString() == create.SerializeToString()


@pytest.mark.parametrize("rootfs_only", [False, True])
@pytest.mark.parametrize("env", [None, {}])
def test_map_snapshot_without_env_or_token_initializes_identity(rootfs_only, env):
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_rootfs_only = rootfs_only
    request._resolved_snapshot_runtime_envs = {}
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    request.env = env
    create = map_create_request(request, "clone-1", "ns-1", now=NOW)
    assert [binding.handler for binding in create.action_bindings] == ["egress", "runtime-init"]
    assert json.loads(create.action_bindings[1].input) == {
        "sandboxId": "clone-1",
        "generation": 1,
        "entrypointPolicy": "keep",
        "preserveRuntimeState": True,
        "envs": {},
    }
    assert not create.envs


@pytest.mark.parametrize("with_token", [False, True])
@pytest.mark.parametrize("env", [None, {}, {"APP": "override"}])
@pytest.mark.parametrize("rootfs_only", [False, True])
def test_map_snapshot_rejects_unknown_runtime_env(execd_token_manager, with_token, env, rootfs_only):
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_rootfs_only = rootfs_only
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    request.env = env
    with pytest.raises(UnsupportedFieldError, match="capture a new snapshot"):
        map_create_request(
            request, "clone-1", "ns-1", now=NOW,
            execd_access_token_verifier=execd_token_manager.mint_env_value() if with_token else None,
        )


def test_map_snapshot_rejects_authentication_downgrade():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = {}
    request._resolved_snapshot_execd_auth_enabled = True
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    with pytest.raises(UnsupportedFieldError, match="requires a new execd token"):
        map_create_request(request, "clone-1", "ns-1", now=NOW)


def test_map_snapshot_authenticated_rejects_missing_runtime_init_extension():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = {}
    request._resolved_snapshot_execd_auth_enabled = True
    with pytest.raises(UnsupportedFieldError, match="bootstrap.execd.runtime-init"):
        map_create_request(request, "clone-1", "ns-1", now=NOW)


def test_map_snapshot_legacy_without_runtime_init_skips_binding_and_env_check():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = None
    create = map_create_request(request, "clone-1", "ns-1", now=NOW)
    assert [binding.handler for binding in create.action_bindings] == ["egress"]
    assert not create.envs


def test_map_snapshot_empty_env_without_runtime_init_uses_legacy_binding():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = None
    request.env = {}
    create = map_create_request(request, "clone-1", "ns-1", now=NOW)
    assert [binding.handler for binding in create.action_bindings] == ["egress"]
    assert not create.envs


def test_map_snapshot_env_requires_runtime_init_extension():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = {}
    request.env = {"APP": "override"}
    with pytest.raises(UnsupportedFieldError, match="bootstrap.execd.runtime-init"):
        map_create_request(request, "clone-1", "ns-1", now=NOW)


@pytest.mark.parametrize("env", [
    {"APP": None}, {"": "x"}, {"A" * 257: "x"}, {"环" * 86: "x"},
    {"\ud800": "x"}, {"execd_access_token": "forbidden"}, {"EXECD_RUNTIME_INIT": "1"},
    {"A\x00B": "x"}, {"A": "private\x00value"},
    {"PROJECT=REGION": "cn"}, {"OPENSANDBOX_ID=spoofed": "1"}, {"EXECD_ACCESS_TOKEN=fake": "1"},
])
@pytest.mark.parametrize("inherited", [False, True])
def test_map_snapshot_validates_merged_runtime_env(env, inherited):
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = env if inherited else {}
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    request.env = {} if inherited else env
    with pytest.raises(UnsupportedFieldError, match="env"):
        map_create_request(request, "clone-1", "ns-1", now=NOW)


@pytest.mark.parametrize("with_token", [False, True])
def test_map_snapshot_limits_combined_runtime_env_payload(execd_token_manager, with_token):
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = {"INHERITED": "x" * 1024}
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    request.env = {"OVERRIDE": ""}
    verifier = execd_token_manager.mint_env_value() if with_token else None
    baseline = map_create_request(
        request, "clone-1", "ns-1", now=NOW, execd_access_token_verifier=verifier,
    ).action_bindings[1].input
    capacity = 64 * 1024 - len(baseline.encode("utf-8"))
    request.env["OVERRIDE"] = "x" * capacity
    create = map_create_request(
        request, "clone-1", "ns-1", now=NOW, execd_access_token_verifier=verifier,
    )
    assert len(create.action_bindings[1].input.encode("utf-8")) == 64 * 1024
    request.env["OVERRIDE"] += "x"
    with pytest.raises(UnsupportedFieldError, match="64 KiB"):
        map_create_request(
            request, "clone-1", "ns-1", now=NOW, execd_access_token_verifier=verifier,
        )


def test_map_snapshot_without_token_replays_inherited_runtime_env():
    request = _snapshot_restore_request({"cpu": "2", "memory": "1Gi"})
    request.snapshot_id = "snap-1"
    request._resolved_snapshot_runtime_envs = {"APP": "captured"}
    request.extensions = {"bootstrap.execd.runtime-init": "enable"}
    create = map_create_request(request, "clone-1", "ns-1", now=NOW)
    payload = json.loads(create.action_bindings[1].input)
    assert payload["envs"] == {"APP": "captured"}
    assert payload["preserveRuntimeState"] is True
    assert "accessTokenHash" not in payload
    assert "accessTokenVerifier" not in payload
    assert not create.envs


def test_map_create_snapshot_without_caller_limits_is_valid():
    create = map_create_request(
        _snapshot_restore_request(None),
        "sbx-1",
        "ns-1",
        now=NOW,
        pool_resources={"cpu": "1", "memory": "512Mi", "pids": "128"},
        snapshot_limits={"cpu": "2", "memory": "1Gi"},
        pool_is_resource_aware=True,
    )
    assert create.resources.limits.cpu == "2"


@pytest.mark.parametrize("rootfs_only", [False, True])
def test_snapshot_restore_rejects_network_policy(rootfs_only):
    request = _base_request(network_policy=NetworkPolicy(default_action="deny", egress=[]))
    request.snapshot_id = "snap-1"
    request._resolved_rootfs_only = rootfs_only

    with pytest.raises(UnsupportedFieldError) as exc:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)

    assert exc.value.field == "networkPolicy"
    assert exc.value.status_code == 400


def test_snapshot_restore_rejects_credential_proxy_with_hint():
    request = _base_request(
        network_policy=NetworkPolicy(default_action="deny", egress=[]),
        credential_proxy={"enabled": True},
    )
    request.snapshot_id = "snap-1"

    with pytest.raises(UnsupportedFieldError, match="omit credentialProxy") as exc:
        map_create_request(request, "sbx-1", "ns-1", now=NOW)

    assert exc.value.field == "networkPolicy"
