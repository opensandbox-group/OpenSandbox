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

"""Check the built detail page with a scripted BFF and Playwright's browser clock."""

import os
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

DIST = Path(__file__).resolve().parents[1] / "dist"


class PauseResume(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        if not (DIST / "index.html").is_file():
            raise RuntimeError("Run npm run build in console/web first")
        pw = sync_playwright().start()
        cls.addClassCleanup(pw.stop)
        cls.browser = pw.chromium.launch(executable_path=os.getenv("CHROMIUM_PATH"))
        cls.addClassCleanup(cls.browser.close)

    def open_detail(self, *states, admin=False):
        self.page = self.browser.new_page(locale="en-US")
        self.addCleanup(self.page.close)
        self.page.clock.install()
        self.calls = []
        self.pending = []
        self.errors = []
        self.page.on("pageerror", lambda error: self.errors.append(error))
        prefix = "/api/admin" if admin else "/api"
        query = "?tenant=studio" if admin else ""
        self.target = f"{prefix}/sandboxes/first{query}"
        self.states = list(states)

        def route(r):
            url = urlsplit(r.request.url)
            if url.netloc != "console.test":
                return r.abort()
            if not url.path.startswith("/api/"):
                name = url.path[1:] if url.path.startswith("/assets/") else "index.html"
                return r.fulfill(path=DIST / name)
            if url.path == "/api/auth/me":
                return r.fulfill(
                    json={"role": "admin" if admin else "tenant", "tenant": "studio"}
                )
            self.calls.append(
                (r.request.method, url.path + ("?" + url.query if url.query else ""))
            )
            if r.request.method == "POST":
                return r.fulfill(status=202, body="")
            state = self.states.pop(0) if self.states else "unexpected"
            if state == "hung":
                self.pending.append(r)
                return
            if state == "error":
                return r.fulfill(status=503, json={"message": "Fixture unavailable"})
            return r.fulfill(
                json={
                    "id": url.path.split("/")[-1],
                    "status": {"state": state, "message": state},
                    "image": {"uri": "ubuntu:24.04"},
                    "entrypoint": ["sleep", "600"],
                }
            )

        self.page.route("**/*", route)
        self.page.goto("http://console.test/sandboxes/first" + query)
        self.tag = self.page.locator(".ant-tag").first
        expect(self.tag).to_have_text(states[0])

    def button(self, name):
        return self.page.get_by_role("button", name=name)

    def start(self, *states, action="Resume", admin=False):
        self.open_detail(
            "Paused" if action == "Resume" else "Running", *states, admin=admin
        )
        with self.page.expect_response(
            lambda r: r.request.method == "GET" and r.url.endswith(self.target),
            timeout=3500,
        ):
            self.button(action).click()
        expect(self.tag).to_have_text(states[0])
        expect(self.button(action)).to_be_disabled()
        path, sep, query = self.target.partition("?")
        self.assertEqual(
            self.calls,
            [
                ("GET", self.target),
                ("POST", f"{path}/{action.lower()}{sep}{query}"),
                ("GET", self.target),
            ],
        )

    def tick(self, state):
        with self.page.expect_request(
            lambda r: r.url.endswith(self.target), timeout=3500
        ):
            self.page.clock.fast_forward(2100)
        expect(self.tag).to_have_text(state)
        self.assertEqual(self.calls[-1], ("GET", self.target))

    def tearDown(self):
        calls = self.calls.copy()
        self.page.clock.fast_forward(6000)
        self.page.evaluate("() => document.readyState")
        self.assertEqual(self.calls, calls, "polling continued after completion")
        self.assertFalse(self.states)
        self.assertFalse(self.errors)

    def test_resume(self):
        self.start("Resuming", "Running")
        expect(self.button("Shell")).to_be_disabled()
        self.tick("Running")
        expect(self.button("Shell")).to_be_enabled()

    def test_pause(self):
        self.start("Pausing", "Paused", action="Pause")
        self.tick("Paused")
        expect(self.button("Resume")).to_be_enabled()
        expect(self.button("Shell")).to_be_disabled()

    def test_old_state_first(self):
        self.start("Paused", "Resuming", "Running")
        self.tick("Resuming")
        self.tick("Running")
        expect(self.button("Shell")).to_be_enabled()

    def test_immediate(self):
        self.start("Running")
        expect(self.button("Shell")).to_be_enabled()

    def test_admin(self):
        self.start("Resuming", "Running", admin=True)
        self.tick("Running")

    def test_idle(self):
        self.open_detail("Running")
        self.assertEqual(self.calls, [("GET", self.target)])

    def test_entry(self):
        self.open_detail("Resuming", "Running")
        self.tick("Running")
        self.assertEqual(self.calls, [("GET", self.target)] * 2)

    def test_failed(self):
        self.start("Resuming", "Failed")
        self.tick("Failed")
        expect(self.page.locator(".ant-message-error")).to_have_text("Failed")
        expect(self.button("Shell")).to_be_disabled()

    def test_error(self):
        self.start("Resuming", "error")
        self.page.clock.fast_forward(2100)
        expect(self.page.get_by_text("Fixture unavailable")).to_be_visible()

    def test_refresh(self):
        self.start("Resuming", "Running")
        self.button("Refresh").click()
        expect(self.tag).to_have_text("Running")

    def change_target(self, dest, admin):
        self.start("Resuming", "Paused", admin=admin)
        self.page.evaluate(
            """dest => {
            history.pushState({}, '', dest)
            dispatchEvent(new PopStateEvent('popstate'))
        }""",
            dest,
        )
        expect(self.tag).to_have_text("Paused")
        self.assertEqual(
            self.calls[-1], ("GET", ("/api/admin" if admin else "/api") + dest)
        )

    def test_navigate(self):
        self.change_target("/sandboxes/second", False)

    def test_change_tenant(self):
        self.change_target("/sandboxes/first?tenant=other", True)

    def test_timeout(self):
        self.start("Resuming")
        self.page.clock.fast_forward(120000)
        expect(
            self.page.get_by_text("Status refresh timed out", exact=False)
        ).to_be_visible()

    def test_hung_read(self):
        self.start("Resuming", "hung")
        with self.page.expect_request(
            lambda r: r.url.endswith(self.target), timeout=3500
        ):
            self.page.clock.fast_forward(2100)
        self.page.clock.fast_forward(120000)
        expect(
            self.page.get_by_text("Status refresh timed out", exact=False)
        ).to_be_visible()
        self.assertEqual(len(self.pending), 1)
        self.pending[0].abort()
        expect(self.page.locator(".ant-message-error")).to_have_count(0)


if __name__ == "__main__":
    unittest.main()
