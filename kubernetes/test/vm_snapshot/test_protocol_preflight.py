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

"""Offline regression for the actual descriptor/Go-layout mismatch on 221."""
import tempfile
import unittest
import subprocess
import sys
from pathlib import Path

from google.protobuf import descriptor_pb2

from protocol_preflight import check_checkpoint_binding


def binding_source(*, stale_descriptor=False):
    descriptor = descriptor_pb2.FileDescriptorProto(name="tasks.proto")
    message = descriptor.message_type.add(name="CheckpointTaskRequest")
    message.field.add(name="container_id", number=1, type=9)
    message.field.add(name="parent_checkpoint", number=2, type=9)
    if not stale_descriptor:
        message.field.add(name="criu_state", number=3, type=9)
    message.field.add(name="options", number=3 if stale_descriptor else 4,
                      type=11, type_name=".google.protobuf.Any")
    raw = ", ".join(f"0x{n:02x}" for n in descriptor.SerializeToString())
    return '''package tasks
type CheckpointTaskRequest struct {
    ContainerID string `protobuf:"bytes,1,opt,name=container_id,json=containerId,proto3"`
    ParentCheckpoint string `protobuf:"bytes,2,opt,name=parent_checkpoint,json=parentCheckpoint,proto3"`
    CriuState string `protobuf:"bytes,3,opt,name=criu_state,json=criuState,proto3"`
    Options *anypb.Any `protobuf:"bytes,4,opt,name=options,proto3"`
}
var file_tasks_proto_rawDesc = []byte{
''' + raw + '\n}\n'


class ProtocolPreflightTest(unittest.TestCase):
    def inspect_source(self, text):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "tasks.pb.go"
            path.write_text(text, encoding="utf-8")
            return check_checkpoint_binding(path)

    def test_rejects_stale_any_descriptor_before_any_runtime_call(self):
        errors = self.inspect_source(binding_source(stale_descriptor=True))
        self.assertTrue(errors, "string field at the Any descriptor offset was accepted")
        self.assertTrue(any("field 3" in error for error in errors))

    def test_accepts_consistent_generated_binding(self):
        self.assertEqual(self.inspect_source(binding_source()), [])

    def test_unknown_generated_format_fails_closed(self):
        self.assertTrue(self.inspect_source("package tasks\n"))

    def test_rejects_go_wire_number_drift(self):
        source = binding_source().replace('bytes,4,opt,name=options', 'bytes,5,opt,name=options')
        self.assertTrue(self.inspect_source(source))

    def test_rejects_go_field_type_drift(self):
        source = binding_source().replace('CriuState string', 'CriuState *anypb.Any')
        self.assertTrue(self.inspect_source(source))

    def test_cli_returns_nonzero_for_incompatible_binding(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "tasks.pb.go"
            source.write_text(binding_source(stale_descriptor=True), encoding="utf-8")
            result = subprocess.run(
                [sys.executable, str(Path(__file__).with_name("protocol_preflight.py")), str(source)],
                capture_output=True, text=True,
            )
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("INCOMPATIBLE", result.stdout)


if __name__ == "__main__":
    unittest.main()
