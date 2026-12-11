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
    def test_fast_sandbox_background_download(self) -> None:
        for download, expected in [
            ({}, ("false", "300", "100")),
            (None, ("false", "300", "100")),
            ({"enabled": True, "delay": 7, "maxMBps": 23}, ("true", "7", "23")),
            ({"enabled": True, "delay": 0, "maxMBps": 0}, ("true", "0", "0")),
        ]:
            with self.subTest(download=download):
                rendered = objects(CHARTS / "fast-sandbox", {
                    "runtime": {"enabled": True, "overlaybd": {
                        "enabled": True, "download": download,
                    }},
                })
                daemon = next(obj for obj in rendered if obj["kind"] == "DaemonSet")
                sidecar = next(c for c in daemon["spec"]["template"]["spec"]["containers"]
                               if c["name"] == "overlaybd-ublkd")
                env = {e["name"]: e.get("value") for e in sidecar["env"]}
                self.assertEqual(tuple(env[name] for name in (
                    "OVERLAYBD_DOWNLOAD_ENABLE", "OVERLAYBD_DOWNLOAD_DELAY",
                    "OVERLAYBD_DOWNLOAD_MAX_MBPS",
                )), expected)

    def test_fast_sandbox_download_defaults_keep_overlaybd_disabled(self) -> None:
        rendered = objects(CHARTS / "fast-sandbox")
        daemon = next(obj for obj in rendered if obj["kind"] == "DaemonSet")
        self.assertNotIn("overlaybd-ublkd", [
            c["name"] for c in daemon["spec"]["template"]["spec"]["containers"]
        ])

    def test_fast_sandbox_rejects_invalid_background_download(self) -> None:
        invalid = [("enabled", value) for value in ("true", "false", 1, "")]
        invalid += [(key, value) for key in ("delay", "maxMBps")
                    for value in (-1, 1.5, "01", "+1", "", "1e3", True,
                                  2147483648, "99999999999999999999999")]
        for key, value in invalid:
            with self.subTest(key=key, value=value):
                result = render(CHARTS / "fast-sandbox", {
                    "runtime": {"enabled": True, "overlaybd": {
                        "enabled": True, "download": {key: value},
                    }},
                })
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"runtime.overlaybd.download.{key} must be", result.stderr)

    def test_defaults(self) -> None:
        server = deployment(objects(CHARTS / "server"), "opensandbox-server")
        gateway = deployment(
            objects(CHARTS / "ingress-gateway"), "opensandbox-ingress-gateway"
        )
        self.assertEqual(server["spec"]["replicas"], 1)
        self.assertEqual(server["spec"]["strategy"], {"type": "Recreate"})
        self.assertNotIn("strategy", gateway["spec"])
        for deploy in (server, gateway):
            self.assertNotIn(
                "terminationGracePeriodSeconds", deploy["spec"]["template"]["spec"]
            )
            self.assertNotIn("lifecycle", container(deploy))
        self.assertNotIn("startupProbe", container(gateway))
        self.assertEqual(len(container(server)["volumeMounts"]), 1)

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
