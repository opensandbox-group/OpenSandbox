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

"""Exercise the sandbox create form against a mocked BFF in Chromium."""

import os
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright

DIST = Path(__file__).resolve().parents[1] / "dist"


class SandboxCreate(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        pw = sync_playwright().start()
        cls.addClassCleanup(pw.stop)
        cls.browser = pw.chromium.launch(executable_path=os.getenv("CHROMIUM_PATH"))
        cls.addClassCleanup(cls.browser.close)

    def setUp(self):
        self.page = self.browser.new_page(locale="en-US")
        self.addCleanup(self.page.close)
        self.bodies = []

        def route(r):
            url = urlsplit(r.request.url)
            if url.netloc != "console.test":
                return r.abort()
            if not url.path.startswith("/api/"):
                name = url.path[1:] if url.path.startswith("/assets/") else "index.html"
                return r.fulfill(path=DIST / name)
            if url.path == "/api/auth/me":
                return r.fulfill(json={"role": "tenant", "tenant": "studio"})
            item = {"id": "sbx-1", "status": {"state": "Pending"}}
            if r.request.method == "POST":
                self.bodies.append(r.request.post_data_json)
                return r.fulfill(status=202, json=item)
            return r.fulfill(json=item)

        self.page.route("**/*", route)
        self.page.goto("http://console.test/sandboxes/new")
        self.page.get_by_placeholder("python:3.11").fill("python:3.11")

    def add_row(self, button, key_placeholder, key, value=None):
        self.page.get_by_role("button", name=button).click()
        self.page.get_by_placeholder(key_placeholder, exact=True).last.fill(key)
        if value is not None:
            self.page.get_by_placeholder("value", exact=True).last.fill(value)

    def submit(self):
        with self.page.expect_request(
            lambda r: r.method == "POST" and r.url.endswith("/api/sandboxes")
        ):
            self.page.get_by_role("button", name="Submit").click()
        self.assertEqual(len(self.bodies), 1)
        return self.bodies[0]

    def test_blank_values_are_sent_as_empty_strings(self):
        self.add_row("Add Environment Variable", "KEY", "EMPTY")
        self.add_row("Add Environment Variable", "KEY", "MODE", "production")
        self.add_row("Add Metadata", "name", "owner")
        body = self.submit()
        self.assertEqual(body["env"], {"EMPTY": "", "MODE": "production"})
        self.assertEqual(body["metadata"], {"owner": ""})

    def test_no_rows_omits_env_and_metadata(self):
        body = self.submit()
        self.assertNotIn("env", body)
        self.assertNotIn("metadata", body)


if __name__ == "__main__":
    unittest.main()
