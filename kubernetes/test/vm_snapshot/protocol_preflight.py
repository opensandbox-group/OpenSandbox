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

"""Fail-closed preflight for the containerd checkpoint protobuf binding.

This reads a generated Go API file without changing it. It is intentionally
kept in OpenSandbox so a live checkpoint probe can refuse a known incompatible
runtime before sending a request that would crash the shared daemon.
"""

from __future__ import annotations

import re
import argparse
import json
from pathlib import Path

from google.protobuf import descriptor_pb2


_MESSAGE_RE = re.compile(
    r"type\s+CheckpointTaskRequest\s+struct\s*\{(?P<body>.*?)\n\}",
    re.DOTALL,
)
_RAW_RE = re.compile(
    r"var\s+file_.*?_rawDesc\s*=\s*\[\]byte\{(?P<body>.*?)\n\}",
    re.DOTALL,
)
_TAG_RE = re.compile(
    r'\w+\s+(?P<type>\*?[\w.]+)\s+`protobuf:"[^,]+,(?P<number>\d+),[^"\n]*?name=(?P<name>\w+)[^"\n]*"'
)
_BYTE_RE = re.compile(r"0x([0-9a-fA-F]{2})")


def check_checkpoint_binding(path: str | Path) -> list[str]:
    """Return incompatibilities; an empty list means the binding is coherent."""
    text = Path(path).read_text(encoding="utf-8")
    message_match = _MESSAGE_RE.search(text)
    raw_match = _RAW_RE.search(text)
    if not message_match or not raw_match:
        return ["generated CheckpointTaskRequest descriptor or Go struct is missing"]

    raw = bytes(int(value, 16) for value in _BYTE_RE.findall(raw_match.group("body")))
    descriptor = descriptor_pb2.FileDescriptorProto()
    try:
        descriptor.ParseFromString(raw)
    except Exception as exc:  # pragma: no cover - defensive against malformed generated files
        return [f"cannot decode generated protobuf descriptor: {exc}"]
    request = next((m for m in descriptor.message_type if m.name == "CheckpointTaskRequest"), None)
    if request is None:
        return ["CheckpointTaskRequest is absent from generated protobuf descriptor"]

    descriptor_fields = {field.number: field for field in request.field}
    go_fields = {
        int(match.group("number")): (match.group("name"), match.group("type"))
        for match in _TAG_RE.finditer(message_match.group("body"))
    }
    errors: list[str] = []
    if not go_fields or len(go_fields) != len(_TAG_RE.findall(message_match.group("body"))):
        return ["generated checkpoint fields are missing or repeat a wire number"]
    for number, field in descriptor_fields.items():
        actual = go_fields.get(number)
        expected_type = None
        if field.type == descriptor_pb2.FieldDescriptorProto.TYPE_STRING:
            expected_type = "string"
        elif field.type == descriptor_pb2.FieldDescriptorProto.TYPE_MESSAGE and field.type_name == ".google.protobuf.Any":
            expected_type = "*anypb.Any"
        if actual is None:
            errors.append(f"descriptor field {number} ({field.name}) is absent from Go struct")
        elif expected_type is None or actual != (field.name, expected_type):
            errors.append(
                f"field {number}: descriptor={field.name}/{field.type_name or field.type}; "
                f"Go={actual[0]}/{actual[1]}"
            )
    for number, (name, _) in go_fields.items():
        if number not in descriptor_fields:
            errors.append(f"Go field {number} ({name}) is absent from descriptor")
    return errors


__all__ = ["check_checkpoint_binding"]


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("generated_go", type=Path, help="read-only path to tasks.pb.go")
    args = parser.parse_args()
    try:
        errors = check_checkpoint_binding(args.generated_go)
    except (OSError, UnicodeError) as exc:
        errors = [str(exc)]
    print(json.dumps({"status": "INCOMPATIBLE" if errors else "COHERENT", "errors": errors}, indent=2))
    return 1 if errors else 0


if __name__ == "__main__":
    raise SystemExit(main())
