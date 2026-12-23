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

"""Report freshness across failed preflights and reused CI runners."""

from pathlib import Path
import unittest

from test_credential_bound import ShellCase


class BenchReportFreshnessTest(ShellCase):
    def seed_reports(self, directory):
        directory.mkdir(parents=True, exist_ok=True)
        for name in ("bench-summary", "m1-create", "m2-handshake", "m3-memory", "m4-cpu"):
            (directory / (name + ".json")).write_text('{"status": "OK", "attempt": "old"}')
        (directory / "raw").mkdir(exist_ok=True)
        (directory / "raw" / "old.json").write_text('{}')

    def test_preflight_failure_clears_only_this_leg_reports(self):
        body = r'''
require_live_stack() { [[ "$FAIL_AT" != live ]] || die "fixture: live"; }
bench_require_egress_mode() { [[ "$FAIL_AT" != mode ]] || die "fixture: mode"; }
load_mitm_ca_fingerprint() { [[ "$FAIL_AT" != ca ]] || die "fixture: ca"; }
kind_network() { [[ "$FAIL_AT" == network ]] || echo fixture-network; }
bench_credential_bound
'''
        for leg in ("default", "credential-bound"):
            for custom in (False, True):
                for stage in ("live", "mode", "knobs", "ca", "network", "ca-files", "template"):
                    with self.subTest(leg=leg, custom=custom, stage=stage):
                        reports = Path(self.work) / ("custom-reports" if custom else "bench/" + leg)
                        other = Path(self.work) / "bench" / ("default" if leg == "credential-bound" else "credential-bound")
                        self.seed_reports(reports)
                        self.seed_reports(other)
                        ca = Path(self.work) / "mitm-ca"
                        ca.mkdir(exist_ok=True)
                        for name in ("tls.crt", "echo.crt", "echo.key"):
                            (ca / name).write_text("fixture" if stage != "ca-files" else "")
                        proc = self.sourced(body, check=False, FAIL_AT=stage,
                                            EGRESS_INTERCEPTION_MODE="" if leg == "default" else leg,
                                            BENCH_REPORT_DIR=str(reports) if custom else "",
                                            BENCH_CREATE_N="bad" if stage == "knobs" else "1")
                        self.assertNotEqual(proc.returncode, 0)
                        self.assertIn({"knobs": "non-negative integer", "network": "kind network not found",
                                       "ca-files": "missing", "template": "no template id"}.get(stage, "fixture: " + stage),
                                      proc.stderr)
                        self.assertFalse(reports.exists(), proc.stderr)
                        self.assertTrue((other / "bench-summary.json").exists())


if __name__ == "__main__":
    unittest.main()
