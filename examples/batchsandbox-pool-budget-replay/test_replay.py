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

import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


EXAMPLE = Path(__file__).resolve().parent


class ReplayTests(unittest.TestCase):
    def run_replay(self, path):
        return subprocess.run(
            [sys.executable, str(EXAMPLE / "replay.py"), str(path)],
            capture_output=True,
            encoding="utf-8",
        )

    def assert_rows(self, result, expected):
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertEqual(
            result.stdout.splitlines(),
            [
                "| bufferMin | poolMax | Status | Immediate replicas | Longest batch wait (s) | "
                "Unfinished batches | Unallocated replicas | Ready idle Pod-hours |",
                "| ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: |",
                *expected,
            ],
        )

    def run_json(self, data):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "scenario.json"
            path.write_text(json.dumps(data), encoding="utf-8")
            return self.run_replay(path)

    def run_scenario(self, requests, candidates, *, horizon=5, warmup=1):
        return self.run_json(
            {
                "horizon_seconds": horizon,
                "warmup_seconds": warmup,
                "requests": [
                    {"arrival_seconds": arrival, "replicas": replicas, "hold_seconds": hold}
                    for arrival, replicas, hold in requests
                ],
                "candidates": [
                    {"bufferMin": buffer_min, "poolMax": pool_max}
                    for buffer_min, pool_max in candidates
                ],
            }
        )

    def assert_input_error(self, result, field):
        self.assertEqual(result.returncode, 2)
        self.assertEqual(result.stdout, "")
        self.assertIn("scenario.json", result.stderr)
        self.assertIn(field, result.stderr)
        self.assertNotIn("Traceback", result.stderr)

    def test_steady(self):
        self.assert_rows(
            self.run_replay(EXAMPLE / "testdata" / "steady.json"),
            [
                "| 1 | 3 | OK | 2/2 | 0 | 0 | 0 | 4 |",
                "| 2 | 3 | OK | 2/2 | 0 | 0 | 0 | 10 |",
            ],
        )

    def test_burst(self):
        self.assert_rows(
            self.run_replay(EXAMPLE / "testdata" / "burst.json"),
            [
                "| 1 | 3 | OK | 1/2 | 3600 | 0 | 0 | 5 |",
                "| 2 | 3 | OK | 2/2 | 0 | 0 | 0 | 8 |",
            ],
        )

    def test_at_cap(self):
        self.assert_rows(
            self.run_replay(EXAMPLE / "testdata" / "at-cap.json"),
            [
                "| 2 | 2 | OK | 2/3 | 7200 | 0 | 0 | 3 |",
                "| 2 | 3 | OK | 3/3 | 0 | 0 | 0 | 6 |",
            ],
        )

    def test_stdout_is_repeatable(self):
        path = EXAMPLE / "testdata" / "at-cap.json"
        self.assertEqual(self.run_replay(path).stdout, self.run_replay(path).stdout)

    def test_same_time_arrivals_follow_input_order(self):
        for requests, expected in (
            ([(0, 1, 2), (0, 1, 5)], "| 1 | 1 | OK | 1/2 | 3 | 0 | 0 | 0 |"),
            ([(0, 1, 5), (0, 1, 2)], "| 1 | 1 | OK | 1/2 | 0 | 1 | 1 | 0 |"),
        ):
            with self.subTest(requests=requests):
                self.assert_rows(self.run_scenario(requests, [(1, 1)]), [expected])

    def test_warmup_completes_before_arrival_at_same_second(self):
        self.assert_rows(
            self.run_scenario([(2, 1, 1), (0, 1, 1)], [(1, 1)]),
            ["| 1 | 1 | OK | 2/2 | 0 | 0 | 0 | 0.000278 |"],
        )

    def test_replenishment_accounts_for_pods_already_warming(self):
        self.assert_rows(
            self.run_scenario([(0, 1, 5), (1, 1, 5)], [(0, 4)], warmup=3),
            ["| 0 | 4 | OK | 0/2 | 3 | 0 | 0 | 0 |"],
        )

    def test_warmup_at_window_end_leaves_partial_batch_unfinished(self):
        self.assert_rows(
            self.run_scenario([(0, 2, 1)], [(1, 2)], horizon=2, warmup=2),
            ["| 1 | 2 | OK | 1/2 | — | 1 | 1 | 0 |"],
        )

    def test_infeasible_candidate_leaves_other_candidate_results(self):
        self.assert_rows(
            self.run_scenario([(1, 3, 1), (0, 2, 1)], [(1, 1), (5, 5)], horizon=2),
            [
                "| 1 | 1 | Infeasible: requests[0] requires 3 replicas | | | | | |",
                "| 5 | 5 | OK | 5/5 | 0 | 0 | 0 | 0.000833 |",
            ],
        )

    def test_empty_workload_counts_initial_idle_capacity(self):
        self.assert_rows(
            self.run_scenario([], [(2, 3), (0, 0)], horizon=21600),
            [
                "| 2 | 3 | OK | 0/0 | — | 0 | 0 | 12 |",
                "| 0 | 0 | OK | 0/0 | — | 0 | 0 | 0 |",
            ],
        )

    def test_unreadable_scenario(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "scenario.json"
            self.assert_input_error(self.run_replay(path), str(path))

    def test_invalid_json_reports_line(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "scenario.json"
            path.write_text('{\n  "horizon_seconds": }', encoding="utf-8")
            self.assert_input_error(self.run_replay(path), "line 2")

    def test_invalid_utf8_reports_line(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "scenario.json"
            path.write_bytes(b'{\n  "\xff": 0}')
            self.assert_input_error(self.run_replay(path), "line 2")

    def test_excessive_json_nesting(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "scenario.json"
            path.write_text("[" * 2000 + "]" * 2000, encoding="utf-8")
            self.assert_input_error(self.run_replay(path), "scenario")

    def test_invalid_scenario_fields(self):
        request = {"arrival_seconds": 0, "replicas": 1, "hold_seconds": 1}
        candidate = {"bufferMin": 1, "poolMax": 1}
        valid = {
            "horizon_seconds": 5,
            "warmup_seconds": 1,
            "requests": [request],
            "candidates": [candidate],
        }
        for changes, field in (
            ({"horizon_seconds": 0}, "horizon_seconds"),
            ({"warmup_seconds": -1}, "warmup_seconds"),
            ({"warmup_seconds": 1.0}, "warmup_seconds"),
            ({"requests": {}}, "requests"),
            ({"requests": [dict(request, arrival_seconds=-1)]}, "requests[0].arrival_seconds"),
            ({"requests": [dict(request, arrival_seconds=5)]}, "requests[0].arrival_seconds"),
            ({"requests": [dict(request, replicas=True)]}, "requests[0].replicas"),
            ({"requests": [dict(request, replicas=0)]}, "requests[0].replicas"),
            ({"requests": [dict(request, hold_seconds=0)]}, "requests[0].hold_seconds"),
            ({"candidates": [dict(candidate, poolMax="1")]}, "candidates[0].poolMax"),
            ({"candidates": [dict(candidate, poolMax=-1)]}, "candidates[0].poolMax"),
            ({"candidates": [dict(candidate, bufferMin=2)]}, "candidates[0].bufferMin"),
            ({"candidates": [dict(candidate, poolMin=0)]}, "poolMin"),
            ({"candidates": [{"poolMax": 1}]}, "candidates[0].bufferMin"),
        ):
            with self.subTest(changes=changes):
                self.assert_input_error(self.run_json(dict(valid, **changes)), field)


if __name__ == "__main__":
    unittest.main()
