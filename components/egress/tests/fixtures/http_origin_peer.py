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

"""Send one private origin check from the launched mitmdump process."""

import http.client
import json
import os
import socket
import threading
import time
from contextlib import closing
from pathlib import Path


def running():
    # Let the receiver process registration and revision IPC while the parent
    # prepares DNS evidence for this check.
    threading.Thread(target=check_origin, daemon=True).start()


def check_origin():
    root = Path(__file__).parent
    with socket.socket(socket.AF_UNIX) as probe:
        probe.settimeout(15)
        probe.connect(str(root / "probe.sock"))
        with probe.makefile("rb") as reader:
            check = json.loads(reader.readline())
        boot = time.clock_gettime_ns(time.CLOCK_BOOTTIME)
        check["acceptedBootNanos"] = boot
        token = os.environ["OPENSANDBOX_EGRESS_SUBJECT_REVISION_TOKEN"]
        with closing(http.client.HTTPConnection("local")) as conn:
            conn.sock = socket.socket(socket.AF_UNIX)
            conn.sock.settimeout(2)
            conn.sock.connect(str(root / "vault" / "active.sock"))
            conn.request(
                "POST", "/credential-vault/_http-origin", json.dumps(check),
                {"Authorization": "Bearer " + token},
            )
            status = conn.getresponse().status
        result = {
            "pid": os.getpid(), "uid": os.geteuid(), "status": status,
            "bootNanos": boot, "timeNamespace": os.stat("/proc/self/ns/time").st_ino,
        }
        probe.sendall(json.dumps(result).encode() + b"\n")
