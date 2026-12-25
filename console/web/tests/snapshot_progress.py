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

"""Exercise snapshot creation against a mocked BFF in Chromium."""

import os
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

DIST = Path(__file__).resolve().parents[1] / "dist"


class SnapshotProgress(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        pw = sync_playwright().start()
        cls.addClassCleanup(pw.stop)
        cls.browser = pw.chromium.launch(executable_path=os.getenv("CHROMIUM_PATH"))
        cls.addClassCleanup(cls.browser.close)

    def create(
        self, admin=False, initial="Creating", result="Ready", hidden=False, slow=False
    ):
        self.page = self.browser.new_page(locale="en-US")
        self.addCleanup(self.page.close)
        self.page.clock.install()
        self.reads = []
        self.writes = []
        self.held = []
        self.delayed = []
        self.state = initial
        prefix = "/api/admin" if admin else "/api"
        self.detail = prefix + "/snapshots/snap-1" + ("?tenant=studio" if admin else "")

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
            item = {
                "id": "snap-1",
                "sandboxId": "sbx-1",
                "status": {"state": self.state},
            }
            if r.request.method == "POST":
                self.writes.append(r.request.url)
                return r.fulfill(status=202, json=item)
            if r.request.method == "DELETE":
                self.state = "Deleting"
                return r.fulfill(status=204)
            if url.path.endswith("/snap-1"):
                self.reads.append(r.request.url)
                if result == "hung":
                    self.held.append(r)
                    return
                if result == "error":
                    return r.fulfill(
                        status=503, json={"message": "Fixture unavailable"}
                    )
                self.state = result if len(self.reads) > 1 else "Creating"
                item["status"]["state"] = self.state
                return r.fulfill(json=item)
            if slow and self.writes:
                self.delayed.append((r, item))
                return
            show = self.writes and not hidden and "tenant=other" not in url.query
            return r.fulfill(json={"items": [item] if show else []})

        self.page.route("**/*", route)
        self.page.goto("http://console.test/snapshots")
        if admin:
            self.page.get_by_placeholder("Tenant name").fill("studio")
        self.page.get_by_role("button", name="Create from Sandbox").click()
        dialog = self.page.get_by_role("dialog")
        dialog.locator("input").first.fill("sbx-1")
        dialog.get_by_role("button", name="Create", exact=True).click()
        self.row = self.page.locator("tbody tr").filter(has_text="snap-1")
        if hidden or slow:
            expect(dialog).to_be_hidden()
        else:
            expect(self.row).to_contain_text(initial)

    def tick(self):
        with self.page.expect_event(
            "requestfinished", lambda r: r.url.endswith(self.detail), timeout=3500
        ):
            self.page.clock.fast_forward(2100)
        self.page.evaluate("() => document.readyState")

    def tearDown(self):
        count = len(self.reads)
        self.page.clock.fast_forward(8000)
        self.page.evaluate("() => document.readyState")
        self.assertEqual(self.reads, ["http://console.test" + self.detail] * count)
        self.assertEqual(len(self.writes), 1)

    def test_ready(self):
        self.create()
        self.tick()
        self.tick()
        expect(self.row).to_contain_text("Ready")

    def test_admin_failure(self):
        self.create(admin=True, result="Failed")
        self.tick()
        self.tick()
        expect(self.row).to_contain_text("Failed")

    def test_immediate(self):
        self.create(initial="Ready")
        self.assertFalse(self.reads)

    def test_not_on_page(self):
        self.create(hidden=True)
        self.tick()
        self.tick()
        expect(self.page.get_by_text("Snapshot snap-1 is ready")).to_be_visible()
        expect(self.row).to_have_count(0)

    def test_error(self):
        self.create(result="error")
        self.tick()
        expect(
            self.page.get_by_text("Fixture unavailable", exact=False)
        ).to_be_visible()

    def test_change_tenant(self):
        self.create(admin=True)
        self.tick()
        self.page.get_by_placeholder("Tenant name").fill("other")
        self.page.get_by_placeholder("Tenant name").press("Enter")
        expect(self.row).to_have_count(0)

    def test_late_list(self):
        self.create(slow=True)
        self.tick()
        self.tick()
        expect(self.page.get_by_text("Snapshot snap-1 is ready")).to_be_visible()
        route, stale = self.delayed.pop()
        route.fulfill(json={"items": [stale]})
        expect(self.row).to_contain_text("Ready")

    def test_unknown_state_stops(self):
        self.create(result="NewPhase")
        self.tick()
        self.tick()
        expect(self.row).to_contain_text("NewPhase")

    def test_navigate(self):
        self.create()
        self.tick()
        self.page.evaluate("""() => {
            history.pushState({}, '', '/sandboxes')
            dispatchEvent(new PopStateEvent('popstate'))
        }""")
        expect(
            self.page.get_by_role("button", name="Create from Sandbox")
        ).to_have_count(0)

    def test_delete(self):
        self.create()
        self.tick()
        self.row.get_by_role("button", name="Delete").click()
        self.page.get_by_role("dialog").get_by_role("button", name="OK").click()
        expect(self.row).to_contain_text("Deleting")

    def test_hung(self):
        self.create(result="hung")
        with self.page.expect_request(
            lambda r: r.url.endswith(self.detail), timeout=3500
        ):
            self.page.clock.fast_forward(2100)
        self.page.clock.fast_forward(300000)
        expect(self.page.get_by_text("timed out", exact=False)).to_be_visible()
        self.held[0].abort()
        expect(self.page.locator(".ant-message-error")).to_have_count(0)


if __name__ == "__main__":
    unittest.main()
