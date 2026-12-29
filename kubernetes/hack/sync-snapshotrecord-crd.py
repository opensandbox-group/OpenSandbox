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

"""Copy controller-gen's SnapshotRecord schema into its Helm wrapper."""

from pathlib import Path

root = Path(__file__).resolve().parents[1]
base = (root / "config/crd/bases/sandbox.opensandbox.io_snapshotrecords.yaml").read_text(encoding="utf-8")
prefix, spec = base.split("\nspec:\n", 1)
prefix = prefix.replace("  name: snapshotrecords.sandbox.opensandbox.io", """    {{- if .Values.crds.keep }}
    helm.sh/resource-policy: keep
    {{- end }}
    {{- with .Values.crds.annotations }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  name: snapshotrecords.sandbox.opensandbox.io
  labels:
    {{- include "opensandbox.labels" . | nindent 4 }}""")
output = "{{- if .Values.crds.install -}}\n" + prefix + "\nspec:\n" + spec + "{{- end }}\n"
(root / "charts/opensandbox-controller/templates/crds/snapshotrecords.yaml").write_text(output, encoding="utf-8", newline="\n")
