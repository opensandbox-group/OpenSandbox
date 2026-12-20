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

"""Clean up stale local opensandbox-server processes and check port readiness.

Self-hosted E2E runners reuse the same host across jobs. GitHub Actions orphan
cleanup only terminates processes carrying the current job's tracking ID, so an
orphaned opensandbox-server (or uvicorn --reload worker) from an earlier job
can keep holding 127.0.0.1:8080 indefinitely. This helper inspects Linux /proc
(with a POSIX ps/lsof fallback for local runs) to terminate only leftover
OpenSandbox server processes and verify that the server port is free.
"""

from __future__ import annotations

import argparse
from collections import deque
from dataclasses import dataclass
import os
from pathlib import Path
import shlex
import signal
import socket
import subprocess
import sys
import time


_PYTHON_OR_SERVER_PREFIXES = ("python", "uvicorn", "uv", "opensandbox")
_VENV_SERVER_TOKENS = (
    "opensandbox_server",
    "opensandbox-server",
    "uvicorn",
    "multiprocessing.spawn",
    "multiprocessing.resource_tracker",
)


@dataclass(frozen=True)
class ProcessInfo:
    pid: int
    ppid: int
    comm: str
    state: str
    argv: tuple[str, ...]
    socket_inodes: frozenset[str]

    @property
    def cmdline_display(self) -> str:
        if self.argv:
            return " ".join(shlex.quote(arg) for arg in self.argv)
        return self.comm or "<unknown>"


def parse_proc_net_tcp_inodes(proc_root: Path, port: int) -> set[str]:
    """Return listening TCP socket inodes bound to ``port`` under ``proc_root``."""
    inodes: set[str] = set()
    for table in ("tcp", "tcp6"):
        path = proc_root / "net" / table
        try:
            lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
        except OSError:
            continue
        for line in lines[1:]:
            parts = line.split()
            if len(parts) < 10:
                continue
            local_addr = parts[1]
            state = parts[3]
            inode = parts[9]
            if state != "0A" or inode == "0":
                continue
            _, sep, hex_port = local_addr.rpartition(":")
            if not sep:
                continue
            try:
                if int(hex_port, 16) == port:
                    inodes.add(inode)
            except ValueError:
                continue
    return inodes


def parse_proc_stat(stat_text: str) -> tuple[str, str, int] | None:
    """Parse (comm, state, ppid) from a Linux /proc/<pid>/stat line."""
    lparen = stat_text.find("(")
    rparen = stat_text.rfind(")")
    if lparen == -1 or rparen == -1 or rparen <= lparen:
        return None
    comm = stat_text[lparen + 1 : rparen]
    fields = stat_text[rparen + 2 :].split()
    if len(fields) < 2:
        return None
    try:
        return comm, fields[0], int(fields[1])
    except ValueError:
        return None


def scan_linux_processes(proc_root: Path, uid: int) -> dict[int, ProcessInfo]:
    """Scan live processes owned by ``uid`` from a Linux /proc tree."""
    procs: dict[int, ProcessInfo] = {}
    try:
        entries = list(proc_root.iterdir())
    except OSError:
        return procs

    for entry in entries:
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        try:
            if entry.stat().st_uid != uid:
                continue
            stat_text = (entry / "stat").read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue

        parsed = parse_proc_stat(stat_text)
        if parsed is None:
            continue
        comm, state, ppid = parsed
        if state == "Z":
            continue

        try:
            raw_cmdline = (entry / "cmdline").read_bytes()
        except OSError:
            continue
        argv = tuple(
            part.decode("utf-8", errors="replace")
            for part in raw_cmdline.split(b"\x00")
            if part
        )

        inodes: set[str] = set()
        fd_dir = entry / "fd"
        try:
            for fd_entry in fd_dir.iterdir():
                try:
                    target = os.readlink(fd_entry)
                except OSError:
                    continue
                if target.startswith("socket:[") and target.endswith("]"):
                    inodes.add(target[8:-1])
        except OSError:
            pass

        procs[pid] = ProcessInfo(
            pid=pid,
            ppid=ppid,
            comm=comm,
            state=state,
            argv=argv,
            socket_inodes=frozenset(inodes),
        )
    return procs


def _linux_protected_ancestors(proc_root: Path, start_pid: int) -> set[int]:
    protected: set[int] = set()
    cur = start_pid
    while cur > 1 and cur not in protected:
        protected.add(cur)
        try:
            stat_text = (proc_root / str(cur) / "stat").read_text(
                encoding="utf-8", errors="replace"
            )
        except OSError:
            break
        parsed = parse_proc_stat(stat_text)
        if parsed is None:
            break
        cur = parsed[2]
    return protected


def _scan_posix_processes_fallback(
    port: int, uid: int
) -> tuple[dict[int, ProcessInfo], set[int]]:
    """Fallback scanner for non-Linux POSIX hosts (e.g. local macOS runs)."""
    procs: dict[int, ProcessInfo] = {}
    try:
        ps_out = subprocess.check_output(
            ["ps", "-u", str(uid), "-o", "pid=,ppid=,args="],
            text=True,
            stderr=subprocess.DEVNULL,
        )
    except (OSError, subprocess.SubprocessError):
        return procs, set()

    for line in ps_out.splitlines():
        parts = line.strip().split(None, 2)
        if len(parts) < 3:
            continue
        try:
            pid = int(parts[0])
            ppid = int(parts[1])
        except ValueError:
            continue
        args_str = parts[2]
        try:
            argv = tuple(shlex.split(args_str))
        except ValueError:
            argv = tuple(args_str.split())
        comm = os.path.basename(argv[0]) if argv else ""
        procs[pid] = ProcessInfo(
            pid=pid,
            ppid=ppid,
            comm=comm,
            state="R",
            argv=argv,
            socket_inodes=frozenset(),
        )

    listener_pids: set[int] = set()
    try:
        lsof_out = subprocess.check_output(
            ["lsof", "-nP", f"-iTCP:{port}", "-sTCP:LISTEN", "-t"],
            text=True,
            stderr=subprocess.DEVNULL,
        )
        for line in lsof_out.splitlines():
            line = line.strip()
            if line.isdigit():
                listener_pids.add(int(line))
    except (OSError, subprocess.SubprocessError):
        pass
    return procs, listener_pids


def _posix_protected_ancestors(procs: dict[int, ProcessInfo], start_pid: int) -> set[int]:
    protected: set[int] = set()
    cur = start_pid
    while cur > 1 and cur not in protected:
        protected.add(cur)
        proc = procs.get(cur)
        if proc is not None:
            cur = proc.ppid
            continue
        try:
            ppid_out = subprocess.check_output(
                ["ps", "-p", str(cur), "-o", "ppid="],
                text=True,
                stderr=subprocess.DEVNULL,
            ).strip()
            if not ppid_out.isdigit():
                break
            cur = int(ppid_out)
        except (OSError, subprocess.SubprocessError):
            break
    return protected


def is_opensandbox_server_argv(argv: tuple[str, ...], repo_root: Path | None) -> bool:
    if not argv:
        return False
    if "opensandbox_server.main" in argv:
        return True
    if any(os.path.basename(arg) == "opensandbox-server" for arg in argv):
        return True
    joined = " ".join(argv)
    if "opensandbox_server" in joined and (
        "uvicorn" in joined or "multiprocessing" in joined
    ):
        return True

    venv_markers = ["/OpenSandbox/server/.venv/"]
    if repo_root is not None:
        venv_markers.append(f"{repo_root.resolve() / 'server' / '.venv'}/")
    if any(marker in argv[0] for marker in venv_markers) and any(
        token in joined for token in _VENV_SERVER_TOKENS
    ):
        return True
    return False


def looks_like_python_or_uv(argv: tuple[str, ...], comm: str) -> bool:
    candidates: list[str] = []
    if comm:
        candidates.append(comm.lower())
    for arg in argv[:3]:
        base = os.path.basename(arg).lower()
        if base and base != "env":
            candidates.append(base)
    return any(
        candidate.startswith(_PYTHON_OR_SERVER_PREFIXES) for candidate in candidates
    )


def select_stale_server_pids(
    procs: dict[int, ProcessInfo],
    listener_pids: set[int],
    protected: set[int],
    repo_root: Path | None,
) -> tuple[list[int], list[ProcessInfo]]:
    """Select leftover OpenSandbox server PIDs ordered parent-before-child.

    Returns ``(target_pids, foreign_listeners)`` where ``foreign_listeners`` are
    processes listening on the target port that do not look like Python/uv/
    OpenSandbox processes and must not be killed automatically.
    """
    targets: set[int] = set()
    foreign_listeners: list[ProcessInfo] = []

    for pid, proc in procs.items():
        if pid in protected:
            continue
        if is_opensandbox_server_argv(proc.argv, repo_root):
            targets.add(pid)
        elif pid in listener_pids:
            if looks_like_python_or_uv(proc.argv, proc.comm):
                targets.add(pid)
            else:
                foreign_listeners.append(proc)

    # Pull in supervisor parents (e.g. uvicorn reloader or uv wrapper) so they
    # cannot respawn a worker after the child is signalled.
    frontier = deque(targets)
    while frontier:
        pid = frontier.popleft()
        proc = procs.get(pid)
        if proc is None:
            continue
        ppid = proc.ppid
        if ppid in protected or ppid in targets or ppid not in procs:
            continue
        parent = procs[ppid]
        if is_opensandbox_server_argv(parent.argv, repo_root) or (
            ppid in listener_pids and looks_like_python_or_uv(parent.argv, parent.comm)
        ):
            targets.add(ppid)
            frontier.append(ppid)

    # Pull in all descendants (e.g. multiprocessing.spawn workers and
    # resource_tracker) of matched server processes.
    children_by_ppid: dict[int, list[int]] = {}
    for pid, proc in procs.items():
        children_by_ppid.setdefault(proc.ppid, []).append(pid)

    frontier = deque(targets)
    while frontier:
        pid = frontier.popleft()
        for child_pid in children_by_ppid.get(pid, ()):
            if child_pid in protected or child_pid in targets:
                continue
            targets.add(child_pid)
            frontier.append(child_pid)

    # Order parents before children so supervisors receive SIGTERM first.
    ordered: list[int] = []
    roots = sorted(pid for pid in targets if procs[pid].ppid not in targets)
    seen: set[int] = set()
    queue: deque[int] = deque(roots)
    while queue:
        pid = queue.popleft()
        if pid in seen:
            continue
        seen.add(pid)
        ordered.append(pid)
        for child_pid in sorted(children_by_ppid.get(pid, ())):
            if child_pid in targets and child_pid not in seen:
                queue.append(child_pid)
    for pid in sorted(targets - seen):
        ordered.append(pid)

    foreign_listeners.sort(key=lambda proc: proc.pid)
    return ordered, foreign_listeners


def _discover(
    port: int, repo_root: Path | None, proc_root: Path | None = None
) -> tuple[dict[int, ProcessInfo], set[int], set[int]]:
    uid = os.getuid()
    self_pid = os.getpid()
    effective_proc = proc_root or Path("/proc")
    if (effective_proc / "net" / "tcp").exists():
        inodes = parse_proc_net_tcp_inodes(effective_proc, port)
        procs = scan_linux_processes(effective_proc, uid)
        listener_pids = {
            pid for pid, proc in procs.items() if proc.socket_inodes & inodes
        }
        protected = _linux_protected_ancestors(effective_proc, self_pid)
        return procs, listener_pids, protected

    procs, listener_pids = _scan_posix_processes_fallback(port, uid)
    protected = _posix_protected_ancestors(procs, self_pid)
    return procs, listener_pids, protected


def is_port_listening(host: str, port: int, timeout: float = 1.0) -> bool:
    """Return True if ``host:port`` accepts TCP connections or stalls on connect."""
    try:
        with socket.create_connection((host, port), timeout=timeout):
            return True
    except ConnectionRefusedError:
        return False
    except (TimeoutError, socket.timeout):
        # On loopback, a closed port refuses immediately; a timeout indicates a
        # bound listener whose accept queue is stalled (e.g. mid-reload).
        return True
    except OSError:
        return False


def _is_pid_alive(pid: int, proc_root: Path | None = None) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    effective_proc = proc_root or Path("/proc")
    stat_path = effective_proc / str(pid) / "stat"
    if stat_path.exists():
        try:
            parsed = parse_proc_stat(stat_path.read_text(encoding="utf-8", errors="replace"))
        except OSError:
            return False
        if parsed is not None and parsed[1] == "Z":
            return False
    elif not effective_proc.exists():
        try:
            stat = subprocess.check_output(
                ["ps", "-p", str(pid), "-o", "stat="],
                text=True,
                stderr=subprocess.DEVNULL,
            ).strip()
        except (OSError, subprocess.SubprocessError):
            return False
        if not stat or stat.startswith("Z"):
            return False
    return True


def _terminate_pids(
    pids: list[int],
    procs: dict[int, ProcessInfo],
    term_timeout: float = 5.0,
    kill_timeout: float = 3.0,
) -> None:
    for pid in pids:
        proc = procs.get(pid)
        cmd = proc.cmdline_display if proc else "<unknown>"
        print(f"[e2e-server-cleanup] Sending SIGTERM to PID {pid}: {cmd}", flush=True)
        try:
            os.kill(pid, signal.SIGTERM)
        except OSError:
            pass

    deadline = time.monotonic() + term_timeout
    remaining = list(pids)
    while remaining and time.monotonic() < deadline:
        remaining = [pid for pid in remaining if _is_pid_alive(pid)]
        if remaining:
            time.sleep(0.2)

    if remaining:
        for pid in remaining:
            proc = procs.get(pid)
            cmd = proc.cmdline_display if proc else "<unknown>"
            print(f"[e2e-server-cleanup] Sending SIGKILL to PID {pid}: {cmd}", flush=True)
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                pass
        kill_deadline = time.monotonic() + kill_timeout
        while remaining and time.monotonic() < kill_deadline:
            remaining = [pid for pid in remaining if _is_pid_alive(pid)]
            if remaining:
                time.sleep(0.2)


def _format_listener_diagnostics(
    host: str, port: int, repo_root: Path | None
) -> str:
    procs, listener_pids, _ = _discover(port, repo_root)
    if listener_pids:
        lines = [f"{host}:{port} is still occupied by:"]
        for pid in sorted(listener_pids):
            proc = procs.get(pid)
            cmd = proc.cmdline_display if proc else "<owned by another user>"
            lines.append(f"  PID {pid}: {cmd}")
        return "\n".join(lines)
    return (
        f"{host}:{port} is still accepting connections "
        "(listener may be owned by another user or container)."
    )


def cmd_cleanup(host: str, port: int, repo_root: Path | None) -> int:
    # Two passes catch a worker spawned by a uvicorn reloader right before SIGTERM.
    for _ in range(2):
        procs, listener_pids, protected = _discover(port, repo_root)
        targets, foreign_listeners = select_stale_server_pids(
            procs, listener_pids, protected, repo_root
        )
        for proc in foreign_listeners:
            print(
                f"[e2e-server-cleanup] Ignoring non-OpenSandbox listener PID {proc.pid}: "
                f"{proc.cmdline_display}",
                file=sys.stderr,
                flush=True,
            )
        if not targets:
            break
        _terminate_pids(targets, procs)

    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        if not is_port_listening(host, port):
            print(f"[e2e-server-cleanup] Verified {host}:{port} is free.", flush=True)
            return 0
        time.sleep(0.25)

    print(
        f"[e2e-server-cleanup] {_format_listener_diagnostics(host, port, repo_root)}",
        file=sys.stderr,
        flush=True,
    )
    return 1


def cmd_check_free(host: str, port: int, repo_root: Path | None) -> int:
    if not is_port_listening(host, port):
        return 0
    print(
        f"[e2e-server-check] Refusing to start opensandbox-server: "
        f"{_format_listener_diagnostics(host, port, repo_root)}",
        file=sys.stderr,
        flush=True,
    )
    return 1


def cmd_wait_free(host: str, port: int, timeout: float) -> int:
    deadline = time.monotonic() + timeout
    while True:
        if not is_port_listening(host, port):
            return 0
        if time.monotonic() >= deadline:
            return 1
        time.sleep(0.25)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)

    for name in ("cleanup", "check-free", "wait-free"):
        sub = subparsers.add_parser(name)
        sub.add_argument("--host", default="127.0.0.1")
        sub.add_argument("--port", type=int, default=8080)
        sub.add_argument("--repo-root", type=Path, default=None)
        if name == "wait-free":
            sub.add_argument("--timeout", type=float, default=5.0)

    args = parser.parse_args(argv)
    if args.command == "cleanup":
        return cmd_cleanup(args.host, args.port, args.repo_root)
    if args.command == "check-free":
        return cmd_check_free(args.host, args.port, args.repo_root)
    return cmd_wait_free(args.host, args.port, args.timeout)


if __name__ == "__main__":
    raise SystemExit(main())
