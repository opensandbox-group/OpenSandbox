# Copyright 2026 The OpenSandbox Authors
# SPDX-License-Identifier: Apache-2.0
"""Compatibility gate runs even on intentionally unsupported interpreters."""
import importlib.metadata
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'mitmscripts'))
from credential_bound_h2 import PINS, PY312_PINS, dependency_versions_supported


class CompatibilityTests(unittest.TestCase):
    def test_exact_supported_interpreter_matrix(self):
        for implementation, version, supported in (
            ('cpython', (3, 10), True), ('cpython', (3, 11), True),
            ('cpython', (3, 9), False), ('cpython', (3, 12), False),
            ('cpython', (3, 13), False), ('cpython', (3, 14), False),
            ('pypy', (3, 11), False),
        ):
            with self.subTest(implementation=implementation, version=version), \
                patch('credential_bound_h2.sys.implementation', SimpleNamespace(name=implementation)), \
                patch('credential_bound_h2.sys.version_info', version), \
                patch('credential_bound_h2.importlib.metadata.version', side_effect=PINS.__getitem__):
                self.assertIs(dependency_versions_supported(), supported)

    def test_py312_pins_are_exclusive_and_exact(self):
        for version in ((3, 10), (3, 11), (3, 12), (3, 13)):
            for mismatch in (None, *PY312_PINS):
                pins = dict(PY312_PINS)
                if mismatch:
                    pins[mismatch] = '0'
                with (
                    self.subTest(version=version, mismatch=mismatch),
                    patch('credential_bound_h2.sys.version_info', version),
                    patch('credential_bound_h2.importlib.metadata.version', side_effect=pins.__getitem__),
                ):
                    self.assertIs(dependency_versions_supported(), version == (3, 12) and mismatch is None)

    def test_package_gate_still_requires_every_exact_pin(self):
        with patch('credential_bound_h2.sys.version_info', (3, 11)), \
                patch('credential_bound_h2.importlib.metadata.version', return_value='0'):
            self.assertFalse(dependency_versions_supported())

    def test_missing_candidate_dependency_is_unsupported(self):
        with (
            patch('credential_bound_h2.sys.version_info', (3, 12)),
            patch('credential_bound_h2.importlib.metadata.version',
                  side_effect=importlib.metadata.PackageNotFoundError),
        ):
            self.assertFalse(dependency_versions_supported())

    def test_actual_pinned_interpreter_gate(self):
        version = sys.version_info[:2]
        candidate = version == (3, 12) and importlib.metadata.version("mitmproxy") == "12.3.2"
        expected = sys.implementation.name == 'cpython' and (version in ((3, 10), (3, 11)) or candidate)
        self.assertEqual(dependency_versions_supported(), expected)


if __name__ == '__main__':
    unittest.main()
