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

from copy import deepcopy
import logging

import pytest
from pydantic import ValidationError

from opensandbox_server import config as config_module
from opensandbox_server.config import EgressConfig, EgressScanConfig, load_config
from opensandbox_server.services.constants import OPENSANDBOX_EGRESS_SCAN_CONFIG
from opensandbox_server.services.helpers import scan_detection_egress_env, split_egress_env, validate_scan_docker_host_config
from opensandbox_server.services.k8s.egress_helper import validate_scan_quarantine_pod_spec


def test_scan_default_and_trusted_sampling():
    assert scan_detection_egress_env(EgressConfig()) == {}
    for mode in ("detect", "quarantine"):
        cfg = EgressConfig(mode="dns+nft", scan_detection=EgressScanConfig(mode=mode, sample_rate=30))
        values = scan_detection_egress_env(cfg)
        assert values["OPENSANDBOX_EGRESS_DROP_TELEMETRY"] == "sample"
        assert values["OPENSANDBOX_EGRESS_DROP_LOG_RATE"] == "30/second"
        for key in values:
            if "DROP_" not in key:
                with pytest.raises(ValueError):
                    split_egress_env({key: "attacker"})
    with pytest.raises(ValueError):
        split_egress_env({OPENSANDBOX_EGRESS_SCAN_CONFIG: '{"mode":"off"}'})


def test_scan_deprecated_threshold_fields_warn_only_when_explicitly_set(tmp_path, monkeypatch):
    monkeypatch.setattr(config_module, "_config", None, raising=False)
    monkeypatch.setattr(config_module, "_config_path", None, raising=False)

    # App logging disables propagation on opensandbox_server, so attach a handler directly.
    records: list[logging.LogRecord] = []

    class _Capture(logging.Handler):
        def emit(self, record: logging.LogRecord) -> None:
            records.append(record)

    config_logger = logging.getLogger("opensandbox_server.config")
    handler = _Capture(level=logging.WARNING)
    config_logger.addHandler(handler)
    try:
        clean_file = tmp_path / "clean.toml"
        clean_file.write_text(
            '[runtime]\ntype = "docker"\nexecd_image = "opensandbox/execd:latest"\n\n'
            '[egress]\nmode = "dns+nft"\n\n'
            '[egress.scan_detection]\nmode = "detect"\nallow_ingress_ports = [8080]\n'
            'webhook = "https://soc.internal.example/hook"\n',
            encoding="utf-8",
        )
        load_config(clean_file)
        assert not records

        # Explicit values matching defaults must still trigger the deprecation warning,
        # and a repeated load_config() for the same file (CLI + main.py startup) must
        # only emit it once.
        defaults_file = tmp_path / "defaults.toml"
        defaults_file.write_text(
            '[runtime]\ntype = "docker"\nexecd_image = "opensandbox/execd:latest"\n\n'
            '[egress]\nmode = "dns+nft"\n\n'
            '[egress.scan_detection]\nmode = "detect"\nsample_rate = 20\nport_fanout = 16\n',
            encoding="utf-8",
        )
        loaded_defaults = load_config(defaults_file)
        assert loaded_defaults.egress.scan_detection.sample_rate == 20
        assert loaded_defaults.egress.scan_detection.port_fanout == 16
        assert len(records) == 1
        assert "port_fanout, sample_rate" in records[0].getMessage()
        assert "1.4.0" in records[0].getMessage()

        load_config(defaults_file)
        assert len(records) == 1

        records.clear()
        config_file = tmp_path / "sandbox.toml"
        config_file.write_text(
            '[runtime]\ntype = "docker"\nexecd_image = "opensandbox/execd:latest"\n\n'
            '[egress]\nmode = "dns+nft"\n\n'
            '[egress.scan_detection]\nmode = "detect"\ncanary_cidr_hits = 7\ncanary_port_hosts = 4\nip_fanout = 64\n',
            encoding="utf-8",
        )
        loaded = load_config(config_file)
        assert loaded.egress.scan_detection.canary_cidr_hits == 7
        assert loaded.egress.scan_detection.canary_port_hosts == 4
        assert loaded.egress.scan_detection.ip_fanout == 64
        assert len(records) == 1
        assert "canary_cidr_hits, canary_port_hosts, ip_fanout" in records[0].getMessage()
        assert "1.4.0" in records[0].getMessage()
    finally:
        config_logger.removeHandler(handler)


@pytest.mark.parametrize("field,value", [("sample_rate", 0), ("ip_fanout", 4097), ("canary_cidr_hits", -1), ("canary_ports", [0]), ("allow_ingress_ports", [65536]), ("canary_cidrs", ["bad"]), ("webhook", "file:///tmp/x"), ("webhook", "https://user:secret@example.com")])
def test_scan_invalid_config(field, value):
    with pytest.raises(ValidationError):
        EgressScanConfig(**{field: value})


def test_scan_requires_nft_and_preserves_empty_canaries():
    with pytest.raises(ValidationError, match="requires egress.mode"):
        EgressConfig(scan_detection=EgressScanConfig(mode="detect"))
    cfg = EgressConfig(mode="dns+nft", scan_detection=EgressScanConfig(mode="detect", canary_cidrs=[], canary_ports=[]))
    env = scan_detection_egress_env(cfg)
    assert env["OPENSANDBOX_EGRESS_SCAN_CANARY_CIDRS"] == ""
    assert env["OPENSANDBOX_EGRESS_SCAN_CANARY_PORTS"] == ""


@pytest.mark.parametrize("change", [{"privileged": True}, {"cap_add": ["NET_RAW"]}, {"cap_add": ["CAP_NET_ADMIN"]}, {"cap_add": ["ALL"]}, {"cap_add": ["SYS_ADMIN"]}, {"cap_drop": ["NET_ADMIN"]}, {"pid_mode": "host"}, {"network_mode": "host"}])
def test_scan_docker_final_config_rejects_unsafe(change):
    config = {"network_mode": "container:egress-id", "cap_drop": ["NET_ADMIN", "NET_RAW"]}
    validate_scan_docker_host_config(config)
    config.update(change)
    with pytest.raises(ValueError):
        validate_scan_docker_host_config(config)


@pytest.mark.parametrize("change", [{"hostNetwork": True}, {"hostPID": True}, {"shareProcessNamespace": True}, {"ephemeralContainers": [{"name": "debug"}]}, {"initContainers": [{"name": "untrusted-init"}]}])
def test_scan_k8s_final_namespace_boundary(change):
    pod = {"containers": [{"name": "sandbox", "securityContext": {"capabilities": {"drop": ["NET_ADMIN", "NET_RAW"]}}}]}
    validate_scan_quarantine_pod_spec(pod)
    bad = deepcopy(pod)
    bad.update(change)
    with pytest.raises(ValueError):
        validate_scan_quarantine_pod_spec(bad)
