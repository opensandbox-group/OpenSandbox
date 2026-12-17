#!/usr/bin/env python3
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

"""Render-only chart regressions. Requires Helm and PyYAML; no cluster is used."""

import argparse
import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from typing import Any

import yaml

CHARTS = Path(__file__).resolve().parents[1] / "charts"
PACKAGE: Path | None = None


def render(
    chart: Path, values: dict[str, Any] | None = None
) -> subprocess.CompletedProcess[str]:
    with tempfile.TemporaryDirectory() as directory:
        values_file = Path(directory) / "values.json"
        values_file.write_text(json.dumps(values or {}), encoding="utf-8")
        return subprocess.run(
            ["helm", "template", "test", str(chart), "--values", str(values_file)],
            capture_output=True,
            text=True,
            check=False,
        )


def objects(chart: Path, values: dict[str, Any] | None = None) -> list[dict[str, Any]]:
    result = render(chart, values)
    if result.returncode:
        raise AssertionError(result.stderr)
    return [obj for obj in yaml.safe_load_all(result.stdout) if obj]


def resource(rendered: list[dict[str, Any]], kind: str, name: str) -> dict[str, Any]:
    return next(
        obj
        for obj in rendered
        if obj["kind"] == kind and obj["metadata"]["name"] == name
    )


def deployment(rendered: list[dict[str, Any]], name: str) -> dict[str, Any]:
    return resource(rendered, "Deployment", name)


def container(deploy: dict[str, Any]) -> dict[str, Any]:
    return deploy["spec"]["template"]["spec"]["containers"][0]


def config_checksum(rendered: list[dict[str, Any]]) -> str:
    return deployment(rendered, "opensandbox-server")["spec"]["template"]["metadata"][
        "annotations"
    ]["checksum/config"]


class HelmOptionsTests(unittest.TestCase):
    def test_defaults(self) -> None:
        server_rendered = objects(CHARTS / "server")
        server = deployment(server_rendered, "opensandbox-server")
        gateway_rendered = objects(CHARTS / "ingress-gateway")
        gateway = deployment(gateway_rendered, "opensandbox-ingress-gateway")
        self.assertEqual(server["spec"]["replicas"], 1)
        self.assertEqual(server["spec"]["strategy"], {"type": "Recreate"})
        self.assertEqual(
            server["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 45
        )
        self.assertEqual(
            container(server)["lifecycle"],
            {"preStop": {"exec": {"command": ["/bin/sh", "-c", "sleep 5"]}}},
        )
        self.assertEqual(
            container(server)["resources"],
            {
                "limits": {"cpu": "4", "memory": "8Gi"},
                "requests": {"cpu": "2", "memory": "4Gi"},
            },
        )
        self.assertIn(
            "timeout_graceful_shutdown = 30",
            resource(server_rendered, "ConfigMap", "opensandbox-server-config")["data"][
                "config.toml"
            ],
        )
        cleared_server = deployment(
            objects(
                CHARTS / "server",
                {
                    "server": {
                        "terminationGracePeriodSeconds": None,
                        "lifecycle": None,
                    }
                },
            ),
            "opensandbox-server",
        )
        self.assertNotIn(
            "terminationGracePeriodSeconds",
            cleared_server["spec"]["template"]["spec"],
        )
        self.assertNotIn("lifecycle", container(cleared_server))
        for custom_lifecycle in (
            {"preStop": {"httpGet": {"path": "/health", "port": "http"}}},
            {"preStop": {"sleep": {"seconds": 10}}},
        ):
            with self.subTest(lifecycle=custom_lifecycle):
                overridden = deployment(
                    objects(
                        CHARTS / "server",
                        {"server": {"lifecycle": custom_lifecycle}},
                    ),
                    "opensandbox-server",
                )
                self.assertEqual(container(overridden)["lifecycle"], custom_lifecycle)
                self.assertNotIn("exec", container(overridden)["lifecycle"]["preStop"])
        self.assertEqual(gateway["spec"]["replicas"], 2)
        self.assertEqual(
            gateway["spec"]["strategy"],
            {
                "type": "RollingUpdate",
                "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1},
            },
        )
        self.assertEqual(
            gateway["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 60
        )
        self.assertEqual(
            container(gateway)["lifecycle"],
            {"preStop": {"exec": {"command": ["/bin/sh", "-c", "sleep 5"]}}},
        )
        self.assertEqual(
            container(gateway)["resources"],
            {
                "limits": {"cpu": "4", "memory": "8Gi"},
                "requests": {"cpu": "2", "memory": "4Gi"},
            },
        )
        self.assertEqual(
            gateway["spec"]["template"]["spec"]["affinity"],
            {
                "podAntiAffinity": {
                    "preferredDuringSchedulingIgnoredDuringExecution": [
                        {
                            "weight": 100,
                            "podAffinityTerm": {
                                "labelSelector": {
                                    "matchLabels": {
                                        "app.kubernetes.io/name": "opensandbox-ingress-gateway",
                                        "app.kubernetes.io/instance": "test",
                                    }
                                },
                                "topologyKey": "kubernetes.io/hostname",
                            },
                        }
                    ]
                }
            },
        )
        gateway_pdb = resource(
            gateway_rendered, "PodDisruptionBudget", "opensandbox-ingress-gateway"
        )
        self.assertEqual(gateway_pdb["spec"]["minAvailable"], 1)
        self.assertNotIn("maxUnavailable", gateway_pdb["spec"])
        self.assertEqual(
            gateway_pdb["spec"]["selector"]["matchLabels"],
            {
                "app.kubernetes.io/name": "opensandbox-ingress-gateway",
                "app.kubernetes.io/instance": "test",
            },
        )
        gateway_args = container(gateway)["args"]
        for expected_arg in (
            "--http-max-idle-conns=1024",
            "--http-max-idle-conns-per-host=128",
            "--http-idle-conn-timeout=90s",
        ):
            self.assertIn(expected_arg, gateway_args)
        self.assertTrue(
            all(not arg.startswith("--shutdown-timeout=") for arg in gateway_args),
            "default shutdownTimeout must be omitted for released-image compatibility",
        )
        self.assertNotIn("startupProbe", container(gateway))
        self.assertEqual(len(container(server)["volumeMounts"]), 1)

        cleared_gateway = deployment(
            objects(
                CHARTS / "ingress-gateway",
                {
                    "gateway": {
                        "strategy": None,
                        "terminationGracePeriodSeconds": None,
                        "lifecycle": None,
                        "affinity": None,
                    }
                },
            ),
            "opensandbox-ingress-gateway",
        )
        self.assertNotIn("strategy", cleared_gateway["spec"])
        self.assertNotIn(
            "terminationGracePeriodSeconds",
            cleared_gateway["spec"]["template"]["spec"],
        )
        self.assertNotIn("lifecycle", container(cleared_gateway))
        self.assertNotIn("affinity", cleared_gateway["spec"]["template"]["spec"])

        for custom_lifecycle in (
            {"preStop": {"httpGet": {"path": "/status.ok", "port": "http"}}},
            {"preStop": {"sleep": {"seconds": 10}}},
        ):
            with self.subTest(gateway_lifecycle=custom_lifecycle):
                overridden = deployment(
                    objects(
                        CHARTS / "ingress-gateway",
                        {"gateway": {"lifecycle": custom_lifecycle}},
                    ),
                    "opensandbox-ingress-gateway",
                )
                self.assertEqual(container(overridden)["lifecycle"], custom_lifecycle)
                self.assertNotIn("exec", container(overridden)["lifecycle"]["preStop"])

        recreate_gateway = deployment(
            objects(
                CHARTS / "ingress-gateway",
                {"gateway": {"strategy": {"type": "Recreate"}}},
            ),
            "opensandbox-ingress-gateway",
        )
        self.assertEqual(recreate_gateway["spec"]["strategy"], {"type": "Recreate"})
        self.assertNotIn("rollingUpdate", recreate_gateway["spec"]["strategy"])

        custom_affinity = {
            "nodeAffinity": {
                "requiredDuringSchedulingIgnoredDuringExecution": {
                    "nodeSelectorTerms": [
                        {
                            "matchExpressions": [
                                {
                                    "key": "role",
                                    "operator": "In",
                                    "values": ["gateway"],
                                }
                            ]
                        }
                    ]
                }
            }
        }
        affinity_gateway = deployment(
            objects(
                CHARTS / "ingress-gateway",
                {"gateway": {"affinity": custom_affinity}},
            ),
            "opensandbox-ingress-gateway",
        )
        self.assertEqual(
            affinity_gateway["spec"]["template"]["spec"]["affinity"], custom_affinity
        )
        self.assertNotIn(
            "podAntiAffinity", affinity_gateway["spec"]["template"]["spec"]["affinity"]
        )

    def test_core_chart_resource_grace_and_pdb_defaults(self) -> None:
        fsb_rendered = objects(
            CHARTS / "fast-sandbox", {"runtime": {"overlaybd": {"enabled": True}}}
        )
        self.assertFalse(
            any(obj["kind"] == "PodDisruptionBudget" for obj in fsb_rendered),
            "single-replica fast-sandbox-controller must not render a PodDisruptionBudget",
        )
        fsb_ctrl = deployment(fsb_rendered, "fast-sandbox-controller")
        self.assertEqual(
            fsb_ctrl["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 60
        )
        fsb_mgr = container(fsb_ctrl)
        self.assertEqual(
            fsb_mgr["resources"],
            {
                "limits": {"cpu": "4", "memory": "4Gi"},
                "requests": {"cpu": "2", "memory": "2Gi"},
            },
        )
        for expected_arg in (
            "--kube-client-qps=100",
            "--kube-client-burst=200",
            "--fastlet-proxy-request-cpu=1",
            "--fastlet-proxy-request-memory=512Mi",
            "--fastlet-proxy-limit-cpu=2",
            "--fastlet-proxy-limit-memory=1Gi",
        ):
            self.assertIn(expected_arg, fsb_mgr["args"])
        fsb_ds = resource(fsb_rendered, "DaemonSet", "firecracker-runtime")
        ublkd = next(
            c
            for c in fsb_ds["spec"]["template"]["spec"]["containers"]
            if c["name"] == "overlaybd-ublkd"
        )
        self.assertEqual(
            ublkd["resources"], {"requests": {"cpu": "2", "memory": "4Gi"}}
        )

        osb_ctrl = deployment(
            objects(CHARTS / "controller"), "opensandbox-controller-manager"
        )
        self.assertEqual(
            osb_ctrl["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 30
        )
        self.assertEqual(
            container(osb_ctrl)["resources"],
            {
                "limits": {"cpu": "1", "memory": "1Gi"},
                "requests": {"cpu": "500m", "memory": "512Mi"},
            },
        )

        node_agent = resource(
            objects(CHARTS / "node-agent"),
            "DaemonSet",
            "test-opensandbox-node-agent",
        )
        self.assertEqual(
            node_agent["spec"]["updateStrategy"],
            {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": 1}},
        )
        self.assertEqual(
            node_agent["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 60
        )
        self.assertEqual(
            container(node_agent)["resources"],
            {
                "limits": {"cpu": 1, "memory": "1Gi"},
                "requests": {"cpu": "500m", "memory": "512Mi"},
            },
        )

    def test_snapshot_exclude_containers(self) -> None:
        flag = "--snapshot-exclude-containers"
        for snapshot, expected in (
            ({}, []),
            ({"excludeContainers": None}, []),
            (
                {"excludeContainers": [" egress ", "istio-proxy "]},
                [f"{flag}=egress,istio-proxy"],
            ),
        ):
            with self.subTest(snapshot=snapshot):
                values = {"controller": {"snapshot": snapshot}}
                rendered = objects(CHARTS / "controller", values)
                controller = deployment(rendered, "opensandbox-controller-manager")
                args = container(controller)["args"]
                self.assertEqual([arg for arg in args if arg.startswith(flag)], expected)

    def test_reject_invalid_snapshot_exclude_containers(self) -> None:
        for value, message in (
            ("egress", "must be a list"),
            (["egress", 42], "entries must be strings"),
            (["   "], "valid RFC 1123 DNS labels"),
            (["egress,istio-proxy"], "valid RFC 1123 DNS labels"),
            (["Egress"], "valid RFC 1123 DNS labels"),
            (["bad_name"], "valid RFC 1123 DNS labels"),
            (["$(POD_NAMESPACE)"], "valid RFC 1123 DNS labels"),
            (["a" * 64], "valid RFC 1123 DNS labels"),
        ):
            with self.subTest(value=value):
                values = {"controller": {"snapshot": {"excludeContainers": value}}}
                result = render(CHARTS / "controller", values)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("controller.snapshot.excludeContainers", result.stderr)
                self.assertIn(message, result.stderr)

    def test_server_strategy_with_legacy_values(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            chart = Path(directory) / "server"
            shutil.copytree(CHARTS / "server", chart)
            values_file = chart / "values.yaml"
            values = yaml.safe_load(values_file.read_text(encoding="utf-8"))
            for key in ("strategy", "terminationGracePeriodSeconds", "lifecycle"):
                values["server"].pop(key)
            values.pop("extraFiles")
            # --reuse-values uses the old defaults, so replace the chart values
            # instead of letting Helm merge the new defaults into an override.
            for strategy in ("missing", None, {}):
                with self.subTest(strategy=strategy):
                    if strategy != "missing":
                        values["server"]["strategy"] = strategy
                    values_file.write_text(yaml.safe_dump(values), encoding="utf-8")
                    deploy = deployment(objects(chart), "opensandbox-server")
                    self.assertEqual(
                        deploy["spec"].get("strategy"), {"type": "Recreate"}
                    )

    def test_rollout_and_lifecycle_overrides(self) -> None:
        strategy = {
            "type": "RollingUpdate",
            "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1},
        }
        lifecycle = {"preStop": {"exec": {"command": ["/bin/sh", "-c", "sleep 20"]}}}
        for chart, key, name in (
            ("server", "server", "opensandbox-server"),
            ("ingress-gateway", "gateway", "opensandbox-ingress-gateway"),
        ):
            for grace in (0, 90):
                with self.subTest(chart=chart, grace=grace):
                    values = {
                        key: {
                            "strategy": strategy,
                            "terminationGracePeriodSeconds": grace,
                            "lifecycle": lifecycle,
                        }
                    }
                    deploy = deployment(objects(CHARTS / chart, values), name)
                    self.assertEqual(deploy["spec"]["strategy"], strategy)
                    self.assertEqual(
                        deploy["spec"]["template"]["spec"][
                            "terminationGracePeriodSeconds"
                        ],
                        grace,
                    )
                    self.assertEqual(container(deploy)["lifecycle"], lifecycle)

    def test_gateway_ha_pdb_pool_and_shutdown_options(self) -> None:
        single_replica = objects(
            CHARTS / "ingress-gateway", {"gateway": {"replicaCount": 1}}
        )
        self.assertFalse(
            any(obj["kind"] == "PodDisruptionBudget" for obj in single_replica),
            "single-replica ingress-gateway must not render a PodDisruptionBudget",
        )

        disabled_pdb = objects(
            CHARTS / "ingress-gateway",
            {
                "gateway": {
                    "replicaCount": 2,
                    "podDisruptionBudget": {"enabled": False},
                }
            },
        )
        self.assertFalse(
            any(obj["kind"] == "PodDisruptionBudget" for obj in disabled_pdb),
            "podDisruptionBudget.enabled=false must suppress PodDisruptionBudget",
        )

        max_unavail_rendered = objects(
            CHARTS / "ingress-gateway",
            {
                "fullnameOverride": "custom-gw",
                "gateway": {
                    "replicaCount": 3,
                    "podDisruptionBudget": {"maxUnavailable": 1},
                },
            },
        )
        max_unavail_pdb = resource(
            max_unavail_rendered, "PodDisruptionBudget", "custom-gw"
        )
        self.assertEqual(max_unavail_pdb["spec"]["maxUnavailable"], 1)
        self.assertNotIn("minAvailable", max_unavail_pdb["spec"])
        self.assertEqual(
            max_unavail_pdb["spec"]["selector"]["matchLabels"]["app.kubernetes.io/name"],
            "custom-gw",
        )

        both_pdb = render(
            CHARTS / "ingress-gateway",
            {
                "gateway": {
                    "replicaCount": 2,
                    "podDisruptionBudget": {"minAvailable": 1, "maxUnavailable": 1},
                }
            },
        )
        self.assertNotEqual(both_pdb.returncode, 0)
        self.assertIn("set either minAvailable or maxUnavailable", both_pdb.stderr)

        custom_flags = deployment(
            objects(
                CHARTS / "ingress-gateway",
                {
                    "gateway": {
                        "shutdownTimeout": "90s",
                        "httpConnectionPool": {
                            "maxIdleConns": 0,
                            "maxIdleConnsPerHost": 0,
                            "idleConnTimeout": "0s",
                        },
                    }
                },
            ),
            "opensandbox-ingress-gateway",
        )
        for expected_arg in (
            "--shutdown-timeout=90s",
            "--http-max-idle-conns=0",
            "--http-max-idle-conns-per-host=0",
            "--http-idle-conn-timeout=0s",
        ):
            self.assertIn(expected_arg, container(custom_flags)["args"])

        # Simulate `helm upgrade --reuse-values` where newly added subtrees are absent
        # while pre-existing empty maps (strategy, lifecycle, affinity) remain `{}`.
        with tempfile.TemporaryDirectory() as directory:
            chart = Path(directory) / "ingress-gateway"
            shutil.copytree(CHARTS / "ingress-gateway", chart)
            values_file = chart / "values.yaml"
            values = yaml.safe_load(values_file.read_text(encoding="utf-8"))
            for key in (
                "shutdownTimeout",
                "podDisruptionBudget",
                "httpConnectionPool",
            ):
                values["gateway"].pop(key, None)
            values_file.write_text(yaml.safe_dump(values), encoding="utf-8")
            legacy_rendered = objects(chart)
            legacy_deploy = deployment(legacy_rendered, "opensandbox-ingress-gateway")
            self.assertEqual(
                legacy_deploy["spec"]["strategy"],
                {
                    "type": "RollingUpdate",
                    "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1},
                },
            )
            self.assertEqual(
                container(legacy_deploy)["lifecycle"],
                {"preStop": {"exec": {"command": ["/bin/sh", "-c", "sleep 5"]}}},
            )
            self.assertIn(
                "podAntiAffinity",
                legacy_deploy["spec"]["template"]["spec"]["affinity"],
            )
            self.assertEqual(
                resource(
                    legacy_rendered,
                    "PodDisruptionBudget",
                    "opensandbox-ingress-gateway",
                )["spec"]["minAvailable"],
                1,
            )
            for expected_arg in (
                "--http-max-idle-conns=1024",
                "--http-max-idle-conns-per-host=128",
                "--http-idle-conn-timeout=90s",
            ):
                self.assertIn(expected_arg, container(legacy_deploy)["args"])

    def test_gateway_startup_probe(self) -> None:
        probe = {
            "httpGet": {"path": "/status.ok", "port": "http"},
            "periodSeconds": 2,
            "failureThreshold": 60,
        }
        default = deployment(
            objects(CHARTS / "ingress-gateway"), "opensandbox-ingress-gateway"
        )
        deploy = deployment(
            objects(CHARTS / "ingress-gateway", {"gateway": {"startupProbe": probe}}),
            "opensandbox-ingress-gateway",
        )
        self.assertEqual(container(deploy)["startupProbe"], probe)
        for key in ("livenessProbe", "readinessProbe"):
            self.assertEqual(container(deploy)[key], container(default)[key])

    def test_gateway_rbac_and_fastpath_identity(self) -> None:
        default_rendered = objects(CHARTS / "ingress-gateway")
        default_deploy = deployment(default_rendered, "opensandbox-ingress-gateway")
        self.assertTrue(
            all(not arg.startswith("--namespace=") for arg in container(default_deploy)["args"])
        )
        default_role = resource(
            default_rendered, "ClusterRole", "opensandbox-ingress-gateway-reader-full"
        )
        self.assertEqual(
            default_role["rules"],
            [
                {
                    "apiGroups": ["sandbox.opensandbox.io"],
                    "resources": ["batchsandboxes", "batchsandboxes/status"],
                    "verbs": ["get", "list", "watch"],
                }
            ],
        )

        agent_role = resource(
            objects(CHARTS / "ingress-gateway", {"gateway": {"providerType": "agent-sandbox"}}),
            "ClusterRole",
            "opensandbox-ingress-gateway-reader-full",
        )
        self.assertEqual(
            agent_role["rules"],
            [
                {
                    "apiGroups": ["agents.x-k8s.io"],
                    "resources": ["sandboxes"],
                    "verbs": ["get", "list", "watch"],
                }
            ],
        )

        fsb_rendered = objects(
            CHARTS / "ingress-gateway",
            {
                "fullnameOverride": "custom-gateway",
                "gateway": {
                    "providerType": "fast-sandbox",
                    "fastpathEndpoint": "fast-sandbox-fastpath.opensandbox-system.svc:9090",
                    "fastSandboxNamespace": "tenant-a",
                    "fastpathAuth": {"enabled": True},
                },
            },
        )
        fsb_role = resource(fsb_rendered, "ClusterRole", "custom-gateway-reader-full")
        self.assertEqual(fsb_role["rules"], [])
        fsb_env = {
            entry["name"]: entry["valueFrom"]["fieldRef"]["fieldPath"]
            for entry in container(deployment(fsb_rendered, "custom-gateway"))["env"]
        }
        self.assertEqual(
            fsb_env,
            {
                "POD_NAMESPACE": "metadata.namespace",
                "POD_SERVICE_ACCOUNT": "spec.serviceAccountName",
            },
        )

    def test_extra_files_content_and_mounts(self) -> None:
        files = {
            "template.yaml": "# template\nkind: Pod\n",
            "empty.txt": "",
            "literal.txt": '{{ .Release.Name }}\n"quoted"\tvalue',
        }
        custom_mount = {"name": "extra", "mountPath": "/custom", "readOnly": True}
        values = {
            "extraFiles": files,
            "server": {
                "fastpath": {"caConfigMap": "fastpath-root-ca"},
                "execdAuth": {"existingSecret": "execd-signing-keys"},
                "volumeMounts": [custom_mount],
                "volumes": [{"name": "extra", "emptyDir": {}}],
            },
        }
        rendered = objects(CHARTS / "server", values)
        data = resource(rendered, "ConfigMap", "opensandbox-server-config")["data"]
        default_data = resource(
            objects(CHARTS / "server"), "ConfigMap", "opensandbox-server-config"
        )["data"]
        self.assertEqual(data, {**default_data, **files})
        mounts = container(deployment(rendered, "opensandbox-server"))["volumeMounts"]
        self.assertIn(custom_mount, mounts)
        mount_names = {mount["mountPath"]: mount["name"] for mount in mounts}
        self.assertEqual(mount_names["/etc/opensandbox/fastpath-ca"], "fastpath-ca")
        self.assertEqual(
            mount_names["/var/run/secrets/opensandbox/execd-signing"],
            "execd-signing-keys",
        )
        for name in files:
            self.assertIn(
                {
                    "name": "config",
                    "mountPath": f"/etc/opensandbox/{name}",
                    "subPath": name,
                    "readOnly": True,
                },
                mounts,
            )

    def test_extra_files_checksum(self) -> None:
        default = config_checksum(objects(CHARTS / "server"))
        first = config_checksum(
            objects(
                CHARTS / "server", {"extraFiles": {"a.yaml": "one", "b.yaml": "two"}}
            )
        )
        reordered = config_checksum(
            objects(
                CHARTS / "server", {"extraFiles": {"b.yaml": "two", "a.yaml": "one"}}
            )
        )
        self.assertEqual(first, reordered)
        self.assertNotEqual(default, first)
        for files in (
            {"a.yaml": "changed", "b.yaml": "two"},
            {"renamed.yaml": "one", "b.yaml": "two"},
            {"a.yaml": "one"},
        ):
            with self.subTest(files=files):
                self.assertNotEqual(
                    first,
                    config_checksum(objects(CHARTS / "server", {"extraFiles": files})),
                )
        self.assertEqual(
            default, config_checksum(objects(CHARTS / "server", {"extraFiles": {}}))
        )
        self.assertNotEqual(
            default,
            config_checksum(
                objects(CHARTS / "server", {"configToml": "[server]\nport = 80\n"})
            ),
        )
        self.assertNotEqual(
            default,
            config_checksum(
                objects(CHARTS / "server", {"server": {"gateway": {"enabled": True}}})
            ),
        )

    def test_reject_invalid_extra_files(self) -> None:
        for files in ("file", True, 42, [], ["file"]):
            with self.subTest(files=files):
                result = render(CHARTS / "server", {"extraFiles": files})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("extraFiles: expected a mapping", result.stderr)

        for name in (
            "config.toml",
            "",
            ".",
            "..",
            "..hidden",
            "../escape",
            "nested/file",
            "bad:key",
            "a" * 254,
        ):
            with self.subTest(name=name):
                result = render(CHARTS / "server", {"extraFiles": {name: "content"}})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("extraFiles", result.stderr)
        for content in (42, True, None, {"nested": "map"}, ["list"]):
            with self.subTest(content=content):
                result = render(CHARTS / "server", {"extraFiles": {"file": content}})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("extraFiles", result.stderr)

        result = render(
            CHARTS / "server",
            {
                "extraFiles": {"fastpath-ca": "content"},
                "server": {"fastpath": {"caConfigMap": "fastpath-root-ca"}},
            },
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("extraFiles: fastpath-ca is reserved", result.stderr)

    def test_packaged_umbrella(self) -> None:
        if PACKAGE is None:
            self.skipTest("pass --package to validate the packaged umbrella chart")
        values = {
            "opensandbox-controller": {
                "controller": {
                    "snapshot": {"excludeContainers": ["egress", "istio-proxy"]}
                }
            },
            "opensandbox-server": {
                "extraFiles": {"custom.yaml": "kind: Pod\n"},
                "server": {
                    "terminationGracePeriodSeconds": 90,
                    "lifecycle": {"preStop": {"exec": {"command": ["sleep", "20"]}}},
                },
            },
            "ingress-gateway": {
                "enabled": True,
                "gateway": {
                    "strategy": {"type": "Recreate"},
                    "terminationGracePeriodSeconds": 0,
                    "startupProbe": {
                        "tcpSocket": {"port": "http"},
                        "failureThreshold": 60,
                    },
                },
            },
        }
        rendered = objects(PACKAGE, values)
        controller = deployment(rendered, "opensandbox-controller-manager")
        self.assertIn(
            "--snapshot-exclude-containers=egress,istio-proxy",
            container(controller)["args"],
        )
        server = deployment(rendered, "opensandbox-server")
        gateway = deployment(rendered, "opensandbox-ingress-gateway")
        self.assertEqual(server["spec"]["strategy"], {"type": "Recreate"})
        self.assertEqual(
            server["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 90
        )
        self.assertEqual(
            container(server)["lifecycle"],
            values["opensandbox-server"]["server"]["lifecycle"],
        )
        self.assertEqual(
            resource(rendered, "ConfigMap", "opensandbox-server-config")["data"][
                "custom.yaml"
            ],
            "kind: Pod\n",
        )
        self.assertEqual(gateway["spec"]["strategy"], {"type": "Recreate"})
        self.assertEqual(
            gateway["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], 0
        )
        self.assertEqual(
            container(gateway)["startupProbe"],
            values["ingress-gateway"]["gateway"]["startupProbe"],
        )

    def test_fast_sandbox_overlaybd_recovery(self) -> None:
        def containers_by_name(values: dict[str, Any]) -> dict[str, dict[str, Any]]:
            ds = resource(
                objects(CHARTS / "fast-sandbox", values),
                "DaemonSet",
                "firecracker-runtime",
            )
            return {c["name"]: c for c in ds["spec"]["template"]["spec"]["containers"]}

        def env_map(ctr: dict[str, Any]) -> dict[str, str]:
            return {e["name"]: e["value"] for e in ctr.get("env", []) if "value" in e}

        # Default auto mode and legacy recoveryTimeout override both use fixed 60s constants.
        for overlaybd in (
            {"enabled": True},
            {"enabled": True, "recoveryMode": "auto", "recoveryTimeout": 120},
        ):
            with self.subTest(overlaybd=overlaybd):
                ctrs = containers_by_name({"runtime": {"overlaybd": overlaybd}})
                agent = ctrs["firecracker-agent"]
                ublkd = ctrs["overlaybd-ublkd"]
                for ctr in (agent, ublkd):
                    env = env_map(ctr)
                    self.assertEqual(env["OVERLAYBD_RECOVERY_MODE"], "auto")
                    self.assertNotIn("OVERLAYBD_RECOVERY_TIMEOUT", env)
                self.assertIn("seq 1 450", agent["args"][0])
                self.assertEqual(ublkd["startupProbe"]["failureThreshold"], 18)

        # Off mode omits startupProbe and uses the shorter 60s socket-wait window.
        ctrs = containers_by_name(
            {"runtime": {"overlaybd": {"enabled": True, "recoveryMode": "off"}}}
        )
        agent = ctrs["firecracker-agent"]
        ublkd = ctrs["overlaybd-ublkd"]
        for ctr in (agent, ublkd):
            env = env_map(ctr)
            self.assertEqual(env["OVERLAYBD_RECOVERY_MODE"], "off")
            self.assertNotIn("OVERLAYBD_RECOVERY_TIMEOUT", env)
        self.assertIn("seq 1 300", agent["args"][0])
        self.assertNotIn("startupProbe", ublkd)

        # Removed "manual" mode and unknown modes fail fast.
        for mode in ("manual", "invalid"):
            with self.subTest(mode=mode):
                result = render(
                    CHARTS / "fast-sandbox",
                    {"runtime": {"overlaybd": {"enabled": True, "recoveryMode": mode}}},
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(
                    "runtime.overlaybd.recoveryMode must be off or auto", result.stderr
                )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--package", type=Path, help="Packaged opensandbox umbrella chart to verify"
    )
    arguments, remaining = parser.parse_known_args()
    PACKAGE = arguments.package
    unittest.main(argv=[__file__, *remaining])
