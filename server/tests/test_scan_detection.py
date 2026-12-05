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

import pytest
from pydantic import ValidationError

from opensandbox_server.config import EgressConfig, EgressScanConfig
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
