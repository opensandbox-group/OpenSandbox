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

"""Unit tests for scripts/cleanup.sh stale rule removal and mitmdump reaping."""

from __future__ import annotations

import os
from pathlib import Path
import stat
import subprocess
import tempfile
import textwrap
import unittest


CLEANUP_SH = Path(__file__).resolve().with_name("cleanup.sh")


class CleanupShIptablesFilterTest(unittest.TestCase):
    def test_removes_legacy_and_current_egress_nat_rules_only(self) -> None:
        with tempfile.TemporaryDirectory(prefix="cleanup-sh-") as tmp:
            root = Path(tmp)
            calls_log = root / "iptables.calls"
            rules_file = root / "nat_output.rules"
            rules_file.write_text(
                textwrap.dedent(
                    """\
                    -P OUTPUT ACCEPT
                    -A OUTPUT -p udp -m udp --dport 53 -m mark --mark 0x1/0xffffffff -j RETURN
                    -A OUTPUT -p udp -m udp --dport 53 -j REDIRECT --to-ports 15353
                    -A OUTPUT -d 127.0.0.0/8 -p tcp -j RETURN
                    -A OUTPUT -d 127.0.0.0/8 -p tcp -m multiport --dports 80,443,8080 -j RETURN
                    -A OUTPUT -p tcp -m mark --mark 0x8/0xffffffff -j RETURN
                    -A OUTPUT -p tcp -m mark --mark 0x10 -j RETURN
                    -A OUTPUT -p tcp -m mark --mark 0x20/0xffffffff -j RETURN
                    -A OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081
                    -A OUTPUT -d 127.0.0.11/32 -j DOCKER_OUTPUT
                    -A OUTPUT -p tcp -m mark --mark 0x40/0xffffffff -j RETURN
                    -A OUTPUT -p udp -m udp --dport 53 -m comment --comment "quoted; touch /tmp/pwn" -j RETURN
                    """
                ),
                encoding="utf-8",
            )

            shim = root / "iptables"
            shim.write_text(
                textwrap.dedent(
                    f"""\
                    #!/bin/sh
                    if [ "$1" = "-t" ] && [ "$2" = "nat" ] && [ "$3" = "-S" ] && [ "$4" = "OUTPUT" ]; then
                        cat "{rules_file}"
                        exit 0
                    fi
                    printf '%s\\n' "$*" >> "{calls_log}"
                    """
                ),
                encoding="utf-8",
            )
            shim.chmod(shim.stat().st_mode | stat.S_IXUSR)

            for stub_name in ("ip6tables", "nft"):
                stub = root / stub_name
                stub.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
                stub.chmod(stub.stat().st_mode | stat.S_IXUSR)

            pkill_stub = root / "pkill"
            pkill_stub.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
            pkill_stub.chmod(pkill_stub.stat().st_mode | stat.S_IXUSR)

            env = dict(os.environ)
            env["PATH"] = f"{root}:/usr/bin:/bin"
            res = subprocess.run(
                ["/bin/sh", str(CLEANUP_SH)],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res.returncode, 0, res.stderr)

            deletes = calls_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(
                deletes,
                [
                    "-t nat -D OUTPUT -p udp -m udp --dport 53 -m mark --mark 0x1/0xffffffff -j RETURN",
                    "-t nat -D OUTPUT -p udp -m udp --dport 53 -j REDIRECT --to-ports 15353",
                    "-t nat -D OUTPUT -d 127.0.0.0/8 -p tcp -j RETURN",
                    "-t nat -D OUTPUT -d 127.0.0.0/8 -p tcp -m multiport --dports 80,443,8080 -j RETURN",
                    "-t nat -D OUTPUT -p tcp -m mark --mark 0x8/0xffffffff -j RETURN",
                    "-t nat -D OUTPUT -p tcp -m mark --mark 0x10 -j RETURN",
                    "-t nat -D OUTPUT -p tcp -m mark --mark 0x20/0xffffffff -j RETURN",
                    "-t nat -D OUTPUT -p tcp -m owner ! --uid-owner 10042 -m multiport --dports 80,443 -j REDIRECT --to-ports 18081",
                ],
            )


class CleanupShMitmdumpReapTest(unittest.TestCase):
    def _run_with_pkill(self, pkill_exit: int, pkill_stderr: str = "") -> tuple[subprocess.CompletedProcess[str], list[str]]:
        with tempfile.TemporaryDirectory(prefix="cleanup-sh-mitm-") as tmp:
            root = Path(tmp)
            events_log = root / "events.log"

            for stub_name in ("iptables", "ip6tables", "nft"):
                stub = root / stub_name
                stub.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
                stub.chmod(stub.stat().st_mode | stat.S_IXUSR)

            stderr_line = f'printf "%s\\n" {pkill_stderr!r} >&2\n' if pkill_stderr else ""
            pkill_stub = root / "pkill"
            pkill_stub.write_text(
                f"#!/bin/sh\n"
                f'printf "pkill %s\\n" "$*" >> "{events_log}"\n'
                f"{stderr_line}"
                f"exit {pkill_exit}\n",
                encoding="utf-8",
            )
            pkill_stub.chmod(pkill_stub.stat().st_mode | stat.S_IXUSR)

            sleep_stub = root / "sleep"
            sleep_stub.write_text(
                f"#!/bin/sh\n"
                f'printf "sleep %s\\n" "$*" >> "{events_log}"\n'
                f"exit 0\n",
                encoding="utf-8",
            )
            sleep_stub.chmod(sleep_stub.stat().st_mode | stat.S_IXUSR)

            env = dict(os.environ)
            env["PATH"] = f"{root}:/usr/bin:/bin"
            res = subprocess.run(
                ["/bin/sh", str(CLEANUP_SH)],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            events = events_log.read_text(encoding="utf-8").splitlines() if events_log.exists() else []
            return res, events

    def test_skips_sleep_and_sigkill_when_no_stray_mitmdump(self) -> None:
        res, events = self._run_with_pkill(pkill_exit=1)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(events, ["pkill -TERM -u mitmproxy -f mitmdump"])
        self.assertIn("no stray mitmdump processes found", res.stderr)

    def test_sleeps_and_sigkills_when_stray_mitmdump_present(self) -> None:
        res, events = self._run_with_pkill(pkill_exit=0)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(
            events,
            [
                "pkill -TERM -u mitmproxy -f mitmdump",
                "sleep 1",
                "pkill -KILL -u mitmproxy -f mitmdump",
            ],
        )
        self.assertIn("stray mitmdump processes reaped", res.stderr)

    def test_skips_sleep_and_exits_zero_on_pkill_error(self) -> None:
        res, events = self._run_with_pkill(pkill_exit=3, pkill_stderr="pkill: invalid user name: mitmproxy")
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(events, ["pkill -TERM -u mitmproxy -f mitmdump"])
        self.assertIn("pkill: invalid user name: mitmproxy", res.stderr)
        self.assertIn("pkill exited 3; skipping mitmdump reap", res.stderr)


if __name__ == "__main__":
    unittest.main()
