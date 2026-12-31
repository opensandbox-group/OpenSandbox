#
# Copyright 2025 The OpenSandbox Authors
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
#
from __future__ import annotations

from datetime import datetime, timezone
from typing import cast

import pytest
from pydantic import ValidationError

from opensandbox.api.lifecycle.models.allocation_summary import AllocationSummary
from opensandbox.api.lifecycle.models.create_sandbox_request import (
    CreateSandboxRequest as ApiCreateSandboxRequest,
)
from opensandbox.api.lifecycle.models.create_sandbox_response import (
    CreateSandboxResponse as ApiCreateSandboxResponse,
)
from opensandbox.api.lifecycle.models.image_spec import ImageSpec as ApiImageSpec
from opensandbox.api.lifecycle.models.lifecycle_hook import LifecycleHook
from opensandbox.api.lifecycle.models.periodic_lifecycle_hook import (
    PeriodicLifecycleHook,
)
from opensandbox.api.lifecycle.models.sandbox import Sandbox as ApiSandbox
from opensandbox.api.lifecycle.models.sandbox_lifecycle import SandboxLifecycle
from opensandbox.api.lifecycle.types import UNSET
from opensandbox.models import CredentialSubstitution
from opensandbox.models.execd import (
    Execution,
    ExecutionError,
    ExecutionLogs,
    ExecutionResult,
    OutputMessage,
)
from opensandbox.models.filesystem import (
    DirectoryListEntry,
    EntryInfo,
    MoveEntry,
    WriteEntry,
)
from opensandbox.models.sandboxes import (
    OSSFS,
    PVC,
    Host,
    SandboxAllocation,
    SandboxFilter,
    SandboxImageAuth,
    SandboxImageSpec,
    SandboxInfo,
    SandboxState,
    SandboxStatus,
    SnapshotFilter,
    Volume,
)
from opensandbox.models.sandboxes import (
    LifecycleHook as DomainLifecycleHook,
)
from opensandbox.models.sandboxes import (
    PeriodicLifecycleHook as DomainPeriodicLifecycleHook,
)
from opensandbox.models.templates import TemplateFilter


@pytest.mark.parametrize(
    "hook_type", [DomainLifecycleHook, DomainPeriodicLifecycleHook]
)
@pytest.mark.parametrize("timeout_seconds", [0, 301])
def test_lifecycle_hooks_preserve_timeout_for_server_validation(
    hook_type: type, timeout_seconds: int
) -> None:
    kwargs: dict[str, object] = {
        "command": ["true"],
        "timeoutSeconds": timeout_seconds,
    }
    if hook_type is DomainPeriodicLifecycleHook:
        kwargs.update(name="sync", schedule="@hourly")

    assert hook_type.model_validate(kwargs).timeout_seconds == timeout_seconds


def test_lifecycle_hooks_reject_blank_commands_and_normalize_periodic_text() -> None:
    with pytest.raises(ValueError, match="command must not be empty"):
        DomainLifecycleHook(command=[" "])

    periodic = DomainPeriodicLifecycleHook(
        name=" sync ",
        schedule=" @hourly ",
        command=["true"],
    )
    assert periodic.name == "sync"
    assert periodic.schedule == "@hourly"

    with pytest.raises(ValueError, match="fields must not be blank"):
        DomainPeriodicLifecycleHook(name=" ", schedule="@hourly", command=["true"])
    with pytest.raises(ValueError, match="command must not be empty"):
        DomainPeriodicLifecycleHook(name="sync", schedule="@hourly", command=[" "])


def test_sandbox_image_spec_supports_positional_image() -> None:
    spec = SandboxImageSpec("python:3.11")
    assert spec.image == "python:3.11"


def test_models_package_exports_credential_substitution() -> None:
    substitution = CredentialSubstitution(
        credential="client-secret",
        placeholder="__client_secret__",
        in_=["body", "query"],
    )

    assert substitution.model_dump(by_alias=True)["in"] == ["body", "query"]


def test_sandbox_image_spec_rejects_blank_image() -> None:
    with pytest.raises(ValueError):
        SandboxImageSpec("   ")


def test_api_image_spec_tolerates_omitted_auth() -> None:
    spec = ApiImageSpec.from_dict({"uri": "python:3.11"})
    assert spec.uri == "python:3.11"
    assert spec.auth is UNSET


def test_api_create_sandbox_response_tolerates_omitted_optional_fields() -> None:
    response = ApiCreateSandboxResponse.from_dict(
        {
            "id": "sandbox-1",
            "status": {"state": "Running"},
            "createdAt": "2025-01-01T00:00:00Z",
            "entrypoint": ["/bin/sh"],
        }
    )
    assert response.metadata is UNSET
    assert response.expires_at is UNSET
    assert response.status.last_transition_at is UNSET


def test_api_create_sandbox_request_serializes_lifecycle_hooks() -> None:
    request = ApiCreateSandboxRequest(
        lifecycle=SandboxLifecycle(
            pre_start=LifecycleHook(command=["/opt/hooks/restore.sh"]),
            periodic=[
                PeriodicLifecycleHook(
                    name="checkpoint",
                    schedule="*/5 * * * *",
                    command=["/opt/hooks/checkpoint.sh"],
                )
            ],
        )
    )

    assert request.to_dict()["lifecycle"] == {
        "preStart": {
            "command": ["/opt/hooks/restore.sh"],
        },
        "periodic": [
            {
                "name": "checkpoint",
                "schedule": "*/5 * * * *",
                "command": ["/opt/hooks/checkpoint.sh"],
            }
        ],
    }


def test_api_sandbox_tolerates_omitted_optional_fields() -> None:
    sandbox = ApiSandbox.from_dict(
        {
            "id": "sandbox-1",
            "image": {"uri": "python:3.11"},
            "status": {"state": "Running"},
            "entrypoint": ["/bin/sh"],
            "createdAt": "2025-01-01T00:00:00Z",
        }
    )
    assert sandbox.allocation is UNSET
    assert sandbox.metadata is UNSET
    assert sandbox.expires_at is UNSET
    assert sandbox.status.last_transition_at is UNSET


def test_api_sandbox_parses_optional_allocation() -> None:
    sandbox = ApiSandbox.from_dict(
        {
            "id": "sandbox-1",
            "status": {"state": "Running"},
            "entrypoint": ["/bin/sh"],
            "createdAt": "2025-01-01T00:00:00Z",
            "allocation": {
                "mode": "pool",
                "poolRef": "default/python",
                "state": "allocated",
            },
        }
    )

    allocation = cast(AllocationSummary, sandbox.allocation)
    assert allocation.pool_ref == "default/python"


def test_sandbox_image_auth_rejects_blank_username_and_password() -> None:
    with pytest.raises(ValueError):
        SandboxImageAuth(username=" ", password="x")
    with pytest.raises(ValueError):
        SandboxImageAuth(username="u", password=" ")


def test_sandbox_states_include_resuming() -> None:
    assert SandboxState.RESUMING == "Resuming"
    assert "Resuming" in SandboxState.values()


@pytest.mark.parametrize("filter_type", [SandboxFilter, SnapshotFilter, TemplateFilter])
@pytest.mark.parametrize("kwargs", [{"page": 0}, {"page": -1}, {"page_size": 0}, {"page_size": 201}])
def test_list_filters_reject_out_of_range_pagination(filter_type, kwargs) -> None:
    with pytest.raises(ValidationError) as exc:
        filter_type(**kwargs)
    assert [error["loc"] for error in exc.value.errors()] == [tuple(kwargs)]


@pytest.mark.parametrize("filter_type", [SandboxFilter, SnapshotFilter, TemplateFilter])
@pytest.mark.parametrize("page,page_size", [(None, None), (1, 1), (2, 200)])
def test_list_filters_accept_valid_pagination(filter_type, page, page_size) -> None:
    filter_ = filter_type(page=page, page_size=page_size)
    assert filter_.page == page
    assert filter_.page_size == page_size


def test_sandbox_status_and_info_alias_dump_is_stable() -> None:
    status = SandboxStatus(
        state="RUNNING", last_transition_at=datetime(2025, 1, 1, tzinfo=timezone.utc)
    )
    info = SandboxInfo(
        id=str(__import__("uuid").uuid4()),
        status=status,
        entrypoint=["/bin/sh"],
        expires_at=datetime(2025, 1, 2, tzinfo=timezone.utc),
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
        image=SandboxImageSpec("python:3.11"),
        metadata={"k": "v"},
    )

    dumped = info.model_dump(by_alias=True, mode="json")
    assert "expires_at" in dumped
    assert "created_at" in dumped
    assert dumped["status"]["last_transition_at"].endswith(("Z", "+00:00"))


def test_sandbox_info_supports_manual_cleanup_expiration() -> None:
    info = SandboxInfo(
        id=str(__import__("uuid").uuid4()),
        status=SandboxStatus(state="RUNNING"),
        entrypoint=["/bin/sh"],
        expires_at=None,
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
        image=SandboxImageSpec("python:3.11"),
    )

    dumped = info.model_dump(by_alias=True, mode="json")
    assert dumped["expires_at"] is None


def test_sandbox_info_exposes_optional_allocation() -> None:
    info = SandboxInfo(
        id=str(__import__("uuid").uuid4()),
        status=SandboxStatus(state="RUNNING"),
        entrypoint=["/bin/sh"],
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
        allocation=SandboxAllocation(
            mode="pool",
            pool_ref="default/python",
            state="allocated",
        ),
    )

    assert info.allocation is not None
    assert info.allocation.pool_ref == "default/python"


def test_filesystem_models_aliases_and_validation() -> None:
    m = MoveEntry(source="/a", destination="/b")
    assert m.src == "/a"
    assert m.dest == "/b"

    info = EntryInfo(
        path="/workspace/file.txt",
        type="file",
        mode=644,
        owner="root",
        group="root",
        size=1,
        modified_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
    )
    assert info.entry_type == "file"
    assert info.model_dump(by_alias=True)["type"] == "file"

    list_entry = DirectoryListEntry(path="/workspace", depth=2)
    assert list_entry.depth == 2

    with pytest.raises(ValueError):
        DirectoryListEntry(path="/workspace", depth=-1)

    with pytest.raises(ValueError):
        WriteEntry(path="  ", data="x")




def test_host_backend_requires_absolute_path() -> None:
    backend = Host(path="/data/shared")
    assert backend.path == "/data/shared"

    with pytest.raises(ValueError, match="absolute path"):
        Host(path="relative/path")

def test_host_backend_accepts_unix_root_path() -> None:
    assert Host(path="/").path == "/"


def test_host_backend_accepts_unix_nested_path() -> None:
    assert Host(path="/mnt/host/project").path == "/mnt/host/project"


def test_host_backend_accepts_windows_backslash_path() -> None:
    backend = Host(path="D:\\sandbox-mnt\\ReMe")
    assert backend.path == "D:\\sandbox-mnt\\ReMe"


def test_host_backend_accepts_windows_forward_slash_path() -> None:
    backend = Host(path="D:/sandbox-mnt/ReMe")
    assert backend.path == "D:/sandbox-mnt/ReMe"


def test_host_backend_accepts_windows_drive_root() -> None:
    assert Host(path="Z:\\").path == "Z:\\"


def test_host_backend_accepts_windows_lowercase_drive() -> None:
    assert Host(path="a:/lower").path == "a:/lower"


def test_host_backend_rejects_relative_path() -> None:
    with pytest.raises(ValueError, match="absolute path"):
        Host(path="relative/path")


def test_host_backend_rejects_dot_relative_path() -> None:
    with pytest.raises(ValueError, match="absolute path"):
        Host(path="./local")


def test_host_backend_rejects_parent_traversal_path() -> None:
    with pytest.raises(ValueError, match="absolute path"):
        Host(path="../parent")


def test_host_backend_rejects_empty_path() -> None:
    with pytest.raises(ValueError, match="absolute path"):
        Host(path="")

def test_pvc_backend_rejects_blank_claim_name() -> None:
    backend = PVC(claimName="my-pvc")
    assert backend.claim_name == "my-pvc"

    with pytest.raises(ValueError, match="blank"):
        PVC(claimName="   ")


def test_ossfs_backend_default_version_is_2_0() -> None:
    backend = OSSFS(
        bucket="bucket-test-3",
        endpoint="oss-cn-hangzhou.aliyuncs.com",
        accessKeyId="ak",
        accessKeySecret="sk",
    )
    assert backend.version == "2.0"


def test_volume_with_host_backend() -> None:
    vol = Volume(
        name="data",
        host=Host(path="/data/shared"),
        mountPath="/mnt/data",
    )
    assert vol.name == "data"
    assert vol.host is not None
    assert vol.host.path == "/data/shared"
    assert vol.pvc is None
    assert vol.mount_path == "/mnt/data"
    assert vol.read_only is False  # default is read-write
    assert vol.sub_path is None


def test_volume_with_pvc_backend() -> None:
    vol = Volume(
        name="models",
        pvc=PVC(claimName="shared-models"),
        mountPath="/mnt/models",
        readOnly=True,
        subPath="v1",
    )
    assert vol.name == "models"
    assert vol.host is None
    assert vol.pvc is not None
    assert vol.pvc.claim_name == "shared-models"
    assert vol.mount_path == "/mnt/models"
    assert vol.read_only is True
    assert vol.sub_path == "v1"


def test_volume_rejects_blank_name() -> None:
    with pytest.raises(ValueError, match="blank"):
        Volume(
            name="   ",
            host=Host(path="/data"),
            mountPath="/mnt",
        )


def test_volume_requires_absolute_mount_path() -> None:
    with pytest.raises(ValueError, match="absolute path"):
        Volume(
            name="test",
            host=Host(path="/data"),
            mountPath="relative/path",
        )


def test_volume_serialization_uses_aliases() -> None:
    vol = Volume(
        name="test",
        pvc=PVC(claimName="my-pvc"),
        mountPath="/mnt/test",
        readOnly=True,
        subPath="sub",
    )
    dumped = vol.model_dump(by_alias=True, mode="json")
    assert "mountPath" in dumped
    assert "readOnly" in dumped
    assert "subPath" in dumped
    assert dumped["pvc"]["claimName"] == "my-pvc"
    assert dumped["readOnly"] is True


def test_volume_rejects_no_backend() -> None:
    with pytest.raises(ValueError, match="none was provided"):
        Volume(
            name="test",
            mountPath="/mnt/test",
        )


def test_volume_rejects_multiple_backends() -> None:
    with pytest.raises(ValueError, match="multiple were provided"):
        Volume(
            name="test",
            host=Host(path="/data"),
            pvc=PVC(claimName="my-pvc"),
            mountPath="/mnt/test",
        )




def _make_output(text: str, *, is_error: bool = False) -> OutputMessage:
    return OutputMessage(text=text, timestamp=0, is_error=is_error)


def _make_result(text: str) -> ExecutionResult:
    return ExecutionResult(text=text, timestamp=0)


def test_execution_str_stdout_only() -> None:
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output("hello"), _make_output("world")],
        ),
    )
    assert str(ex) == "hello\nworld"


def test_execution_str_with_stderr() -> None:
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output("ok")],
            stderr=[_make_output("warn", is_error=True)],
        ),
    )
    assert str(ex) == "ok\n[stderr]\nwarn"


def test_execution_str_with_error() -> None:
    ex = Execution(
        error=ExecutionError(name="RuntimeError", value="boom", timestamp=0),
    )
    assert str(ex) == "[error] RuntimeError: boom"


def test_execution_str_empty() -> None:
    ex = Execution()
    assert str(ex) == ""
    assert ex.complete is None
    assert ex.exit_code is None


def test_execution_text_property() -> None:
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output("line1"), _make_output("line2")],
            stderr=[_make_output("ignored", is_error=True)],
        ),
    )
    assert ex.text == "line1\nline2"


@pytest.mark.parametrize(
    ("parts", "expected"),
    [
        (['{"id":"a', 'b"}\n'], '{"id":"ab"}'),
        (["1234567", "é"], "1234567é"),
        (["ééé", "€\n"], "ééé€"),
        (["12345", "\U0001f600"], "12345\U0001f600"),
        (["12345678", "", "éééé", "end"], "12345678ééééend"),
        (["12345678", "\r", "\n", "next"], "12345678\nnext"),
        # Older servers sent individual lines without terminators.
        (["1234567", "x"], "1234567\nx"),
        (["ééé", "é"], "ééé\né"),
        # A manually constructed message need not be a single UTF-8 line.
        (["abc\ndefg", "next"], "abc\ndefg\nnext"),
        (["12345678", "\udcff"], "12345678\n\udcff"),
    ],
)
def test_execution_command_line_fragments(
    monkeypatch: pytest.MonkeyPatch, parts: list[str], expected: str
) -> None:
    monkeypatch.setattr("opensandbox.models.execd._MAX_COMMAND_LINE_BYTES", 8)
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output(part) for part in parts],
            stderr=[_make_output(part, is_error=True) for part in parts],
        ),
    )
    ex._command_output = "command"
    assert ex.text == expected
    assert str(ex) == f"{expected}\n[stderr]\n{expected}"


def test_execution_text_includes_results() -> None:
    """code-interpreter stores return values in result, not stdout."""
    ex = Execution(
        result=[_make_result("4")],
    )
    assert ex.text == "4"
    assert str(ex) == "4"


def test_execution_text_combines_stdout_and_results() -> None:
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output("3.11.14")],
        ),
        result=[_make_result("4")],
    )
    assert ex.text == "3.11.14\n4"


def test_execution_text_strips_trailing_newlines() -> None:
    """code-interpreter streaming sends chunks with trailing newlines."""
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output("1\n"), _make_output("2\n")],
        ),
    )
    assert ex.text == "1\n2"
    assert str(ex) == "1\n2"


def test_execution_text_preserves_blank_lines_from_split_crlf_events() -> None:
    ex = Execution(
        logs=ExecutionLogs(
            stdout=[_make_output(text) for text in ("a\r", "\n", "\r", "\n", "b\r", "\n")],
            stderr=[_make_output(text, is_error=True) for text in ("error\r", "\n", "detail\r", "\n")],
        ),
    )
    assert ex.text == "a\n\nb"
    assert str(ex) == "a\n\nb\n[stderr]\nerror\ndetail"


def test_isolated_binds_serialize_to_wire_format() -> None:
    from opensandbox.models import (
        BindMount,
        CreateIsolatedSessionRequest,
        IsolatedWorkspaceSpec,
    )

    req = CreateIsolatedSessionRequest(
        workspace=IsolatedWorkspaceSpec(path="/workspace", mode="rw"),
        binds=[
            BindMount(source="/data/in", dest="/mnt/in", readonly=True),
            BindMount(source="/data/out"),
        ],
        uid_mode="userns",
    )
    body = req.model_dump(exclude_none=True)

    assert body["uid_mode"] == "userns"
    assert body["binds"] == [
        {"source": "/data/in", "dest": "/mnt/in", "readonly": True},
        {"source": "/data/out"},
    ]


def test_isolated_binds_omitted_when_unset() -> None:
    from opensandbox.models import (
        CreateIsolatedSessionRequest,
        IsolatedWorkspaceSpec,
    )

    req = CreateIsolatedSessionRequest(
        workspace=IsolatedWorkspaceSpec(path="/workspace"),
    )
    body = req.model_dump(exclude_none=True)
    assert "binds" not in body
    assert "uid_mode" not in body


def test_isolated_overlays_serialize_to_wire_format() -> None:
    from opensandbox.models import (
        CreateIsolatedSessionRequest,
        IsolatedOverlaySpec,
        IsolatedWorkspaceSpec,
    )

    req = CreateIsolatedSessionRequest(
        workspace=IsolatedWorkspaceSpec(path="/workspace", mode="overlay"),
        overlays=[
            IsolatedOverlaySpec(path="/"),
            IsolatedOverlaySpec(
                path="/workspace", mode="overlay", persist=False
            ),
            IsolatedOverlaySpec(path="/data", mode="rw"),
        ],
    )
    body = req.model_dump(exclude_none=True)

    assert body["workspace"] == {"path": "/workspace", "mode": "overlay"}
    assert body["overlays"] == [
        {"path": "/"},
        {"path": "/workspace", "mode": "overlay", "persist": False},
        {"path": "/data", "mode": "rw"},
    ]


def test_isolated_overlays_only_request_is_serializable() -> None:
    from opensandbox.models import (
        CreateIsolatedSessionRequest,
        IsolatedOverlaySpec,
    )

    req = CreateIsolatedSessionRequest(
        overlays=[IsolatedOverlaySpec(path="/workspace", mode="rw")],
    )
    body = req.model_dump(exclude_none=True)

    assert "workspace" not in body
    assert body["overlays"] == [{"path": "/workspace", "mode": "rw"}]


def test_isolated_capabilities_parse_mode_availability() -> None:
    from opensandbox.models import IsolatedCapabilities

    capabilities = IsolatedCapabilities.model_validate(
        {
            "available": True,
            "setpriv_available": False,
            "userns_available": True,
            "setpriv_net_available": False,
            "userns_net_available": True,
        }
    )

    assert capabilities.setpriv_available is False
    assert capabilities.userns_available is True
    assert capabilities.setpriv_net_available is False
    assert capabilities.userns_net_available is True
    assert not hasattr(capabilities, "commit_supported")
    assert not hasattr(capabilities, "diff_supported")


def test_isolated_capabilities_matches_generated_model_fields() -> None:
    import attrs

    from opensandbox.api.execd.models.capabilities_response import CapabilitiesResponse
    from opensandbox.models import IsolatedCapabilities

    generated = {
        field.name for field in attrs.fields(CapabilitiesResponse)
    } - {"additional_properties"}

    assert set(IsolatedCapabilities.model_fields) == generated


def test_secret_fields_and_vault_mutation_dicts_redact_repr() -> None:
    from opensandbox.config import ConnectionConfig
    from opensandbox.models import CredentialVaultPatchRequest

    auth = SandboxImageAuth(username="u", password="registry-secret-value")
    assert "registry-secret-value" not in repr(auth)

    ossfs = OSSFS(
        bucket="b",
        endpoint="oss-cn-hangzhou.aliyuncs.com",
        accessKeyId="ak",
        accessKeySecret="oss-secret-value",
    )
    assert "oss-secret-value" not in repr(ossfs)

    patch = CredentialVaultPatchRequest(
        credentials={
            "add": [
                {
                    "name": "api",
                    "source": {"type": "inline", "value": "vault-inline-secret"},
                }
            ]
        }
    )
    assert "vault-inline-secret" not in repr(patch)

    cfg = ConnectionConfig(transport=None)
    assert cfg.owns_transport is True
