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

from __future__ import annotations

import os
import sys
import unittest
from pathlib import Path
from unittest import mock

TESTS_DIR = Path(__file__).parent
if str(TESTS_DIR) not in sys.path:
    sys.path.insert(0, str(TESTS_DIR))

from test_mitmscripts_system import _load_system_module  # noqa: E402


class MitmscriptsSystemHelpersTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.mod = _load_system_module()

    def test_validate_active_vault_etag(self) -> None:
        self.assertEqual(self.mod._validate_active_vault_etag('"v1.abc_~-2"'), '"v1.abc_~-2"')
        for bad in (None, "", "unquoted", '""', '"bad tag"', '"' + "a" * 129 + '"'):
            with self.subTest(bad=bad):
                with self.assertRaises(self.mod.ActiveVaultLookupError):
                    self.mod._validate_active_vault_etag(bad)

    def test_env_int_range(self) -> None:
        key = "OPENSANDBOX_TEST_HELPER_INT"
        for raw, expected in (("10", 10), ("1", 5), ("99", 5), ("abc", 5), ("  ", 5), ("12.3", 5)):
            with self.subTest(raw=raw):
                with mock.patch.dict(os.environ, {key: raw}):
                    self.assertEqual(self.mod._env_int_range(key, 5, (5, 50)), expected)

    def test_active_vault_host_classifiers(self) -> None:
        self.assertTrue(self.mod._active_vault_host_is_ip("127.0.0.1"))
        self.assertTrue(self.mod._active_vault_host_is_ip("2001:db8::1"))
        self.assertFalse(self.mod._active_vault_host_is_ip("example.com"))

        self.assertTrue(self.mod._active_vault_host_is_fqdn("api.example.com"))
        self.assertFalse(self.mod._active_vault_host_is_fqdn("localhost"))
        self.assertFalse(self.mod._active_vault_host_is_fqdn("a." * 128 + "com"))

    def test_encoding_and_json_helpers(self) -> None:
        self.assertEqual(self.mod._lowercase_percent_escapes("a%2F%3Ab"), "a%2f%3ab")
        self.assertEqual(
            self.mod._go_json_encoded_string_content("<a&b>\u2028\u2029"),
            r"\u003ca\u0026b\u003e\u2028\u2029",
        )
        self.assertEqual(self.mod._split_path_query(""), ("/", None))
        self.assertEqual(self.mod._split_path_query("/v1/a?x=1&y=2"), ("/v1/a", "x=1&y=2"))
        self.assertEqual(self.mod._split_path_query("?only=query"), ("/", "only=query"))

    def test_host_and_path_matching(self) -> None:
        self.assertEqual(self.mod._host_matches("api.example.com", "api.example.com."), (True, 2))
        self.assertEqual(self.mod._host_matches("sub.example.com", "*.example.com"), (True, 1))
        self.assertEqual(self.mod._host_matches("example.com", "*.example.com"), (False, 1))
        self.assertEqual(self.mod._host_matches("other.com", "api.example.com"), (False, 2))

        self.assertTrue(self.mod._path_matches("/api/v1/items", "/api/v1/*"))
        self.assertFalse(self.mod._path_matches("/api/v2/items", "/api/v1/*"))
        self.assertTrue(self.mod._path_matches("/exact", "/exact"))
        self.assertFalse(self.mod._path_matches("/exact/extra", "/exact"))

    def test_log_sanitization_and_escape(self) -> None:
        escaped = self.mod._escape_log_text("ok\nforged\r\x1b[31m\u2028end")
        self.assertNotIn("\n", escaped)
        self.assertNotIn("\r", escaped)
        self.assertNotIn("\u2028", escaped)
        self.assertIn(r"\n", escaped)

        self.assertEqual(self.mod._sanitize_log_token("  req-123/ok:v1  "), "req-123/ok:v1")
        for bad in (None, 123, "", "has space", "bad\nline", "a" * 161):
            with self.subTest(bad=bad):
                self.assertEqual(self.mod._sanitize_log_token(bad), "")

    def test_checked_resolve_header_value(self) -> None:
        self.assertEqual(self.mod._checked_resolve_header_value("ok"), "ok")
        oversized = "x" * (self.mod.MAX_RESOLVE_REQUEST_HEADER_VALUE_BYTES + 1)
        with self.assertRaises(self.mod.CredentialResolveError):
            self.mod._checked_resolve_header_value(oversized)

    def test_encoded_substitution_value_and_single_pass_replace(self) -> None:
        self.assertEqual(self.mod._encoded_substitution_value("a/b+c", "query"), "a%2Fb%2Bc")
        self.assertEqual(self.mod._encoded_substitution_value("a/b+c", "path"), "a%2Fb%2Bc")
        self.assertEqual(
            self.mod._encoded_substitution_value('he"llo', "body", "application/json; charset=utf-8"),
            r'he\"llo',
        )
        self.assertEqual(
            self.mod._encoded_substitution_value("a b+c", "body", "application/x-www-form-urlencoded"),
            "a+b%2Bc",
        )
        self.assertEqual(self.mod._encoded_substitution_value("raw val", "body", "text/plain"), "raw val")

        # Longest placeholder wins and inserted values must never be re-scanned.
        updated, applied = self.mod._replace_literals_once(
            "prefix __TOK__ and __TOK_LONG__",
            [("__TOK__", "__TOK_LONG__"), ("__TOK_LONG__", "SECRET")],
        )
        self.assertEqual(updated, "prefix __TOK_LONG__ and SECRET")
        self.assertEqual(applied, [0, 1])

        unchanged, applied_none = self.mod._replace_literals_once("no match", [("__TOK__", "S")])
        self.assertEqual(unchanged, "no match")
        self.assertEqual(applied_none, [])

    def test_redaction_prefers_longest_match(self) -> None:
        ordered = self.mod._prepare_redactions(["", "abc", "abcdef", "abc"])
        self.assertEqual(ordered, ("abcdef", "abc"))
        self.assertEqual(self.mod._redact_text("token=abcdef and abc", ordered), "token=[REDACTED] and [REDACTED]")


if __name__ == "__main__":
    unittest.main()
