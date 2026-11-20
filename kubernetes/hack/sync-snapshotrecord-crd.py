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
