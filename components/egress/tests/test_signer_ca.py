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

import importlib.util
import multiprocessing
import os
import select
import struct
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

MODULE = Path(__file__).resolve().parents[1] / "mitmscripts" / "signer_ca.py"
spec = importlib.util.spec_from_file_location("tested_signer_ca", MODULE)
reporter = importlib.util.module_from_spec(spec)
spec.loader.exec_module(reporter)


def context_for(certificate, confdir):
    authority = SimpleNamespace(to_pem=lambda: certificate)
    tlsconfig = SimpleNamespace(certstore=SimpleNamespace(default_ca=authority))
    return SimpleNamespace(
        options=SimpleNamespace(confdir=str(confdir)),
        master=SimpleNamespace(addons=SimpleNamespace(get=lambda name: tlsconfig)),
    )


class SignerCAReportTests(unittest.TestCase):
    def read_closed_report(self, source, writer):
        contents = bytearray()
        while True:
            if not select.select([source], [], [], 1)[0]:
                try:
                    os.close(writer)
                except OSError:
                    pass
                self.fail("signer CA report did not close its descriptor")
            chunk = os.read(source.fileno(), reporter.MAX_CA_BYTES + 4)
            if not chunk:
                return bytes(contents)
            contents.extend(chunk)

    def test_reports_loaded_authority_not_replaced_public_file(self):
        loaded = b"public CA already loaded by tlsconfig"
        rotated = b"different CA now on disk"
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "mitmproxy-ca-cert.pem").write_bytes(rotated)
            context = context_for(loaded, directory)
            reader, writer = os.pipe()
            with os.fdopen(reader, "rb") as source:
                with mock.patch.dict(os.environ, {reporter.CA_FD_ENV: str(writer)}):
                    reporter.report_signer_ca(context)
                    self.assertNotIn(reporter.CA_FD_ENV, os.environ)
                    # Reloading the script must not reuse the consumed descriptor.
                    reporter.report_signer_ca(context_for(rotated, directory))
                message = self.read_closed_report(source, writer)
            size = struct.unpack(">I", message[:4])[0]
            self.assertEqual(size, len(loaded))
            self.assertEqual(message[4:], loaded)
            self.assertNotEqual(message[4:], Path(directory, "mitmproxy-ca-cert.pem").read_bytes())

    def test_missing_loaded_authority_fails_child_and_closes_handoff(self):
        reader, writer = os.pipe()
        with os.fdopen(reader, "rb") as source:
            with mock.patch.dict(os.environ, {reporter.CA_FD_ENV: str(writer)}):
                with self.assertRaises(SystemExit):
                    reporter.report_signer_ca(SimpleNamespace())
            self.assertEqual(self.read_closed_report(source, writer), b"")

    def test_empty_certificate_fails_child_without_a_frame(self):
        reader, writer = os.pipe()
        with os.fdopen(reader, "rb") as source:
            with mock.patch.dict(os.environ, {reporter.CA_FD_ENV: str(writer)}):
                with self.assertRaises(SystemExit):
                    reporter.report_signer_ca(context_for(b"", "."))
            self.assertEqual(self.read_closed_report(source, writer), b"")

    def test_installed_reporter_waits_for_tlsconfig_running(self):
        tlsconfig = SimpleNamespace(certstore=None)
        addons = {"tlsconfig": tlsconfig}
        manager = SimpleNamespace(
            get=addons.get,
            add=lambda addon: addons.setdefault(addon.name, addon),
        )
        context = SimpleNamespace(master=SimpleNamespace(addons=manager))
        reader, writer = os.pipe()
        with os.fdopen(reader, "rb") as source:
            with mock.patch.dict(os.environ, {reporter.CA_FD_ENV: str(writer)}):
                reporter.install_signer_ca_reporter(context)
                self.assertFalse(select.select([source], [], [], 0)[0])
                # The core running hook initializes the signer before the
                # appended root addon receives its own running event.
                loaded = b"CA initialized by TlsConfig.running"
                tlsconfig.certstore = SimpleNamespace(
                    default_ca=SimpleNamespace(to_pem=lambda: loaded)
                )
                addon = addons[reporter.REPORTER_NAME]
                addon.running()
                addon.done()
            message = self.read_closed_report(source, writer)
        self.assertEqual(struct.unpack(">I", message[:4])[0], len(loaded))
        self.assertEqual(message[4:], loaded)

    def test_startup_helper_cannot_delay_report_eof(self):
        loaded = b"loaded public signer"
        addons = {"tlsconfig": SimpleNamespace(
            certstore=SimpleNamespace(default_ca=SimpleNamespace(to_pem=lambda: loaded)),
        )}
        manager = SimpleNamespace(get=addons.get, add=lambda addon: addons.setdefault(addon.name, addon))
        context = SimpleNamespace(master=SimpleNamespace(addons=manager))
        reader, writer = os.pipe()
        os.set_inheritable(writer, True)  # Go passed this descriptor through exec.
        with os.fdopen(reader, "rb", buffering=0) as source:
            with mock.patch.dict(os.environ, {reporter.CA_FD_ENV: str(writer)}):
                reporter.install_signer_ca_reporter(context)
                addon = addons[reporter.REPORTER_NAME]
                try:
                    # Model an addon launching a helper after system load but before running.
                    with subprocess.Popen(
                        [sys.executable, "-c", "import sys; sys.stdin.buffer.read()"],
                        stdin=subprocess.PIPE,
                        close_fds=False,
                    ) as helper:
                        addon.running()
                        frame = struct.pack(">I", len(loaded)) + loaded
                        self.assertEqual(source.read(len(frame)), frame)
                        self.assertIsNone(helper.poll(), "the helper must still be alive")
                        self.assertTrue(select.select([source], [], [], 1)[0], "complete report did not reach EOF")
                        self.assertEqual(source.read(1), b"")
                finally:
                    addon.done()

    @unittest.skipUnless(hasattr(os, "fork"), "requires a fork-only child")
    def test_forked_helper_cannot_delay_report_eof(self):
        loaded = b"loaded public signer"
        addons = {"tlsconfig": SimpleNamespace(
            certstore=SimpleNamespace(default_ca=SimpleNamespace(to_pem=lambda: loaded)),
        )}
        manager = SimpleNamespace(get=addons.get, add=lambda addon: addons.setdefault(addon.name, addon))
        context = SimpleNamespace(master=SimpleNamespace(addons=manager))
        reader, writer = os.pipe()
        os.set_inheritable(writer, True)
        fork = multiprocessing.get_context("fork")
        release = fork.Event()
        with os.fdopen(reader, "rb", buffering=0) as source:
            with mock.patch.dict(os.environ, {reporter.CA_FD_ENV: str(writer)}):
                reporter.install_signer_ca_reporter(context)
                addon = addons[reporter.REPORTER_NAME]
                helper = fork.Process(target=release.wait, args=(5,))
                helper.start()
                try:
                    addon.running()
                    frame = struct.pack(">I", len(loaded)) + loaded
                    self.assertEqual(source.read(len(frame)), frame)
                    self.assertTrue(helper.is_alive(), "the fork-only helper must still be alive")
                    self.assertTrue(select.select([source], [], [], 1)[0], "fork-only helper delayed report EOF")
                    self.assertEqual(source.read(1), b"")
                finally:
                    release.set()
                    helper.join(5)
                    helper.close()
                    addon.done()


if __name__ == "__main__":
    unittest.main()
