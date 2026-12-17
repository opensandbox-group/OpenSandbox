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

"""Run: python3 -m unittest discover -s scripts/tests -p 'test_docker_e2e_server.py'."""

from __future__ import annotations

import importlib.util
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
import unittest


SCRIPTS_DIR = Path(__file__).resolve().parents[1]
COMMON_DIR = SCRIPTS_DIR / "common"
CLEANUP_PY = COMMON_DIR / "cleanup_e2e_server.py"
HELPER_SH = COMMON_DIR / "docker-e2e-server.sh"


def _load_cleanup_module():
    spec = importlib.util.spec_from_file_location("cleanup_e2e_server", CLEANUP_PY)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


cleanup_mod = _load_cleanup_module()


def _free_loopback_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


class CleanupE2EServerUnitTest(unittest.TestCase):
    def test_parse_proc_net_tcp_inodes_filters_listen_and_port(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc_root = Path(tmp)
            net_dir = proc_root / "net"
            net_dir.mkdir()
            (net_dir / "tcp").write_text(
                "\n".join(
                    [
                        "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode",
                        "   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 11111 1 0000",
                        "   1: 0100007F:1F90 0100007F:C350 01 00000000:00000000 00:00000000 00000000  1000        0 22222 1 0000",
                        "   2: 0100007F:1F91 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 33333 1 0000",
                    ]
                ),
                encoding="utf-8",
            )
            (net_dir / "tcp6").write_text(
                "\n".join(
                    [
                        "  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode",
                        "   0: 00000000000000000000000000000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 44444 1 0000",
                    ]
                ),
                encoding="utf-8",
            )
            self.assertEqual(
                cleanup_mod.parse_proc_net_tcp_inodes(proc_root, 8080),
                {"11111", "44444"},
            )

    def test_parse_proc_stat_handles_parens_in_comm(self):
        parsed = cleanup_mod.parse_proc_stat("42 (weird (proc) name) S 17 42 42 0 -1")
        self.assertEqual(parsed, ("weird (proc) name", "S", 17))

    def test_scan_linux_processes_reads_sockets_and_skips_zombies(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc_root = Path(tmp)
            uid = os.getuid()

            live = proc_root / "101"
            (live / "fd").mkdir(parents=True)
            (live / "stat").write_text("101 (python3) S 100 101 101", encoding="utf-8")
            (live / "cmdline").write_bytes(b"/repo/server/.venv/bin/python\x00-m\x00opensandbox_server.main\x00")
            os.symlink("socket:[11111]", live / "fd" / "3")

            zombie = proc_root / "102"
            zombie.mkdir()
            (zombie / "stat").write_text("102 (python3) Z 100 102 102", encoding="utf-8")
            (zombie / "cmdline").write_bytes(b"")

            procs = cleanup_mod.scan_linux_processes(proc_root, uid)
            self.assertIn(101, procs)
            self.assertNotIn(102, procs)
            self.assertEqual(procs[101].ppid, 100)
            self.assertEqual(procs[101].socket_inodes, frozenset({"11111"}))

    def test_select_stale_server_pids_orders_parent_before_reloader_workers(self):
        repo = Path("/home/ecs-user/actions-runner/_work/OpenSandbox/OpenSandbox")
        procs = {
            50: cleanup_mod.ProcessInfo(
                pid=50,
                ppid=1,
                comm="bash",
                state="S",
                argv=("bash", "-c", "cleanup opensandbox_server.main"),
                socket_inodes=frozenset(),
            ),
            1000: cleanup_mod.ProcessInfo(
                pid=1000,
                ppid=1,
                comm="uv",
                state="S",
                argv=("uv", "run", "python", "-m", "opensandbox_server.main"),
                socket_inodes=frozenset(),
            ),
            1001: cleanup_mod.ProcessInfo(
                pid=1001,
                ppid=1000,
                comm="python",
                state="S",
                argv=(
                    f"{repo}/server/.venv/bin/python",
                    "-m",
                    "opensandbox_server.main",
                ),
                socket_inodes=frozenset({"11111"}),
            ),
            1002: cleanup_mod.ProcessInfo(
                pid=1002,
                ppid=1001,
                comm="python",
                state="S",
                argv=(
                    f"{repo}/server/.venv/bin/python",
                    "-c",
                    "from multiprocessing.spawn import spawn_main; spawn_main(tracker_fd=5)",
                    "--multiprocessing-fork",
                ),
                socket_inodes=frozenset({"11111"}),
            ),
            1003: cleanup_mod.ProcessInfo(
                pid=1003,
                ppid=1001,
                comm="python",
                state="S",
                argv=(
                    f"{repo}/server/.venv/bin/python",
                    "-c",
                    "from multiprocessing.resource_tracker import main;main(4)",
                ),
                socket_inodes=frozenset(),
            ),
            2000: cleanup_mod.ProcessInfo(
                pid=2000,
                ppid=1,
                comm="java",
                state="S",
                argv=("java", "-jar", "unrelated.jar"),
                socket_inodes=frozenset({"99999"}),
            ),
        }

        targets, foreign = cleanup_mod.select_stale_server_pids(
            procs,
            listener_pids={1001, 1002, 2000},
            protected={50},
            repo_root=repo,
        )
        self.assertEqual(targets, [1000, 1001, 1002, 1003])
        self.assertEqual([proc.pid for proc in foreign], [2000])

    def test_select_orphaned_spawn_worker_listening_on_port(self):
        procs = {
            3001: cleanup_mod.ProcessInfo(
                pid=3001,
                ppid=1,
                comm="python3.10",
                state="S",
                argv=(
                    "/old/deleted/bin/python",
                    "-c",
                    "from multiprocessing.spawn import spawn_main; spawn_main(tracker_fd=4)",
                ),
                socket_inodes=frozenset({"55555"}),
            ),
        }
        targets, foreign = cleanup_mod.select_stale_server_pids(
            procs, listener_pids={3001}, protected=set(), repo_root=None
        )
        self.assertEqual(targets, [3001])
        self.assertEqual(foreign, [])


@unittest.skipUnless(os.name == "posix", "POSIX shell helper test")
class DockerE2EServerShellIntegrationTest(unittest.TestCase):
    def test_cleanup_terminates_stale_python_listener_and_frees_port(self):
        port = _free_loopback_port()
        server_code = (
            "import http.server, socketserver; "
            f"srv = socketserver.TCPServer(('127.0.0.1', {port}), http.server.BaseHTTPRequestHandler); "
            "srv.serve_forever()"
        )
        proc = subprocess.Popen(
            [sys.executable, "-c", server_code],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        try:
            deadline = time.monotonic() + 5.0
            while time.monotonic() < deadline and not cleanup_mod.is_port_listening("127.0.0.1", port):
                time.sleep(0.05)
            self.assertTrue(cleanup_mod.is_port_listening("127.0.0.1", port))

            check_busy = subprocess.run(
                ["bash", str(HELPER_SH), "check-free", "127.0.0.1", str(port)],
                text=True,
                capture_output=True,
                timeout=10,
            )
            self.assertNotEqual(check_busy.returncode, 0)
            self.assertIn(f"127.0.0.1:{port}", check_busy.stderr)

            clean = subprocess.run(
                ["bash", str(HELPER_SH), "cleanup", "127.0.0.1", str(port)],
                text=True,
                capture_output=True,
                timeout=15,
            )
            self.assertEqual(clean.returncode, 0, clean.stderr)
            self.assertIn(f"Sending SIGTERM to PID {proc.pid}", clean.stdout)
            self.assertIn(f"Verified 127.0.0.1:{port} is free", clean.stdout)
            proc.wait(timeout=5)

            check_free = subprocess.run(
                ["bash", str(HELPER_SH), "check-free", "127.0.0.1", str(port)],
                text=True,
                capture_output=True,
                timeout=10,
            )
            self.assertEqual(check_free.returncode, 0, check_free.stderr)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)


if __name__ == "__main__":
    unittest.main()
