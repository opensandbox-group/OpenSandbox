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

"""One allocation per fresh envd. Never use a public E2B endpoint."""

import hashlib
import os
import sys
import time
import unittest
from importlib.metadata import version
from pathlib import Path

os.environ["E2B_CONNECTION_RETRIES"] = "0"

import httpx
from e2b import (
    CommandExitException,
    FileNotFoundException,
    Sandbox,
    SandboxNotRunningException,
    ServiceBusyException,
    TimeoutException,
)


def create(url):
    return Sandbox.create(
        template="base",
        api_url=url,
        sandbox_url=router_url,
        api_key="test-adapter-key",
        http_version="1.1",
        retries=0,
        timeout=120,
        envs={"SDK_LOOP": "hello"},
    )


class SDKLoop(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        digest = hashlib.sha256(Path("/fixture/requirements.txt").read_bytes()).hexdigest()
        print(f"Python {sys.version.split()[0]}, e2b {version('e2b')}, requirements SHA-256 {digest}")

    def test_retry_controls(self):
        with self.assertRaises(ServiceBusyException):
            create(busy_url)
        with self.assertRaises(httpx.ConnectError):
            create(failed_tls_url)

    def test_lifecycle(self):
        self.assertEqual(version("e2b"), "2.62.1")
        sandbox = create(api_url)
        print("PASS create")
        try:
            result = sandbox.commands.run('printf "%s" "$SDK_LOOP"; printf err >&2')
            self.assertEqual((result.stdout, result.stderr, result.exit_code), ("hello", "err", 0))
            self.assertEqual(sandbox.commands.run("id -un").stdout.strip(), "user")
            self.assertTrue(sandbox.is_running())
            with self.assertRaises(CommandExitException) as failed:
                sandbox.commands.run("exit 7")
            self.assertEqual(failed.exception.exit_code, 7)
            # A lost route is also a TimeoutException subclass in this SDK.
            start = time.monotonic()
            with self.assertRaises(TimeoutException) as expired:
                sandbox.commands.run("sleep 5", timeout=1)
            elapsed = time.monotonic() - start
            self.assertIs(type(expired.exception), TimeoutException)
            self.assertGreaterEqual(elapsed, 0.75)
            self.assertLess(elapsed, 5)
            print(f"PASS command output, user, exit codes and timeout after {elapsed:.3f}s")

            path = "/home/user/text"
            for content in ("synthetic α\n", "short"):
                sandbox.files.write(path, content)
                self.assertEqual(sandbox.files.read(path), content)
            binary = "/home/user/binary"
            for data in (bytes(range(256)), b"\xff\x00"):
                sandbox.files.write(binary, data)
                self.assertEqual(bytes(sandbox.files.read(binary, format="bytes")), data)
            with self.assertRaises(FileNotFoundException):
                sandbox.files.read("/home/user/missing")
            print("PASS text, binary, shorter overwrites and missing file")
        finally:
            self.assertTrue(sandbox.kill())
        self.assertFalse(sandbox.is_running())
        with self.assertRaises(SandboxNotRunningException):
            sandbox.files.read(path)
        print("PASS kill and route revocation")


if __name__ == "__main__":
    _, api_url, router_url, busy_url, failed_tls_url = sys.argv
    unittest.main(argv=[sys.argv[0]], verbosity=0)
