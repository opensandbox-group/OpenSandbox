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

"""One-shot public CA handoff over a descriptor owned by the Go launcher."""

import os
import struct
from contextlib import suppress
from typing import Any

from cryptography.hazmat.primitives import serialization

CA_FD_ENV = "OPENSANDBOX_EGRESS_SIGNER_CA_FD"
MAX_CA_BYTES = 64 << 10
REPORTER_NAME = "opensandbox-signer-ca"


class LoadedSignerCAReporter:
    """A root addon appended after the built-in TlsConfig lifecycle hook."""

    name = REPORTER_NAME

    def __init__(self, context: Any, descriptor: int) -> None:
        self.context = context
        self.descriptor: int | None = descriptor
        self.pipe_stat = os.fstat(descriptor)

    def running(self) -> None:
        try:
            report_signer_ca(self.context)
        finally:
            if CA_FD_ENV not in os.environ:
                self.descriptor = None

    def done(self) -> None:
        if self.descriptor is not None:
            os.environ.pop(CA_FD_ENV, None)
            with suppress(OSError):
                # A fork can race with the parent closing and reusing this number.
                if os.path.samestat(self.pipe_stat, os.fstat(self.descriptor)):
                    os.close(self.descriptor)
            self.descriptor = None


def install_signer_ca_reporter(context: Any) -> None:
    value = os.environ.get(CA_FD_ENV)
    if value is None or context.master.addons.get(REPORTER_NAME) is not None:
        return
    if not value.isascii() or not value.isdecimal() or (descriptor := int(value)) < 3:
        raise SystemExit("credential proxy: invalid signer CA handoff")
    try:
        # Go passed the writer through exec; later addons must not pass it on.
        os.set_inheritable(descriptor, False)
        addon = LoadedSignerCAReporter(context, descriptor)
    except OSError:
        raise SystemExit("credential proxy: invalid signer CA handoff") from None
    # Non-inheritable descriptors are closed by exec, not by fork itself.
    os.register_at_fork(after_in_child=addon.done)
    context.master.addons.add(addon)


def report_signer_ca(context: Any) -> None:
    value = os.environ.pop(CA_FD_ENV, None)
    if value is None:
        return
    descriptor = None
    try:
        if not value.isascii() or not value.isdecimal() or int(value) < 3:
            raise ValueError("invalid descriptor")
        descriptor = int(value)
        # The reporter's root running hook follows TlsConfig.running.
        # Check the loaded pair before reporting only the public certificate.
        store = context.master.addons.get("tlsconfig").certstore
        ca = store.default_ca
        key_format = (serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
        if store.default_privatekey.public_key().public_bytes(*key_format) != ca.public_key().public_bytes(*key_format):
            raise ValueError("signer CA does not match signing key")
        certificate = ca.to_pem()
        if not isinstance(certificate, bytes) or not 0 < len(certificate) <= MAX_CA_BYTES:
            raise ValueError("invalid public certificate")
        with os.fdopen(descriptor, "wb") as output:
            descriptor = None
            output.write(struct.pack(">I", len(certificate)))
            output.write(certificate)
    except Exception:
        if descriptor is not None:
            with suppress(OSError):
                os.close(descriptor)
        # Ordinary addon exceptions may only disable a script; fail the child.
        raise SystemExit("credential proxy: signer CA handoff failed") from None
