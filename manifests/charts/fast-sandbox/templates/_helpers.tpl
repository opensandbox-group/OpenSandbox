{{/*
Expand the name of the chart.
*/}}
{{- define "fast-sandbox.name" -}}
{{- default "fast-sandbox" .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "fast-sandbox.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "fast-sandbox.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "fast-sandbox.labels" -}}
helm.sh/chart: {{ include "fast-sandbox.chart" . }}
app.kubernetes.io/name: {{ include "fast-sandbox.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: fast-sandbox
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels for the all-in-one controller (also selected by the
fast-sandbox-fastpath Service).
*/}}
{{- define "fast-sandbox.controllerSelectorLabels" -}}
app: fast-sandbox-controller
control-plane: controller-manager
fast-sandbox.io/control-plane-role: all
{{- end }}

{{/*
Component image reference. Call with a dict: repository, tag, appVersion. An
empty tag falls back to the release-<appVersion> companion image tag built
from the source pinned in manifests/third-party/fast-sandbox.commit.
*/}}
{{- define "fast-sandbox.image" -}}
{{- $tag := .tag | default (printf "release-%s" .appVersion) -}}
{{- printf "%s:%s" .repository $tag -}}
{{- end }}

{{/*
Namespace the workloads run in.
*/}}
{{- define "fast-sandbox.namespace" -}}
{{- default "opensandbox-system" .Values.systemNamespace }}
{{- end }}

{{/*
Whether DART P2P artifact delivery is enabled. Defaults to true when the
p2p map is absent from the values tree, so `helm upgrade --reuse-values`
from a pre-p2p-switch release (whose reused values carry no runtime.p2p
key and therefore skip the new chart default) keeps rendering the DART
resources instead of failing on a nil lookup.
*/}}
{{- define "fast-sandbox.p2pEnabled" -}}
{{- $p2p := dig "p2p" (dict) (.Values.runtime | default dict) -}}
{{- if hasKey $p2p "enabled" -}}{{ $p2p.enabled }}{{- else -}}true{{- end -}}
{{- end -}}

{{/*
Whether opt-in shared-filesystem volumeStore is enabled. Safely defaults to
false when the volumeStore map is absent or null (for example during
`helm upgrade --reuse-values` from a pre-volumeStore release).
*/}}
{{- define "fast-sandbox.volumeStoreEnabled" -}}
{{- $runtime := .Values.runtime | default dict -}}
{{- $vs := index $runtime "volumeStore" -}}
{{- if and (kindIs "map" $vs) $vs.enabled -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{/*
Effective volumeStore delivery mode: "csi-pvc" when existingClaim is non-empty,
otherwise "hostpath".
*/}}
{{- define "fast-sandbox.volumeStoreDeliveryMode" -}}
{{- $runtime := .Values.runtime | default dict -}}
{{- $vs := index $runtime "volumeStore" -}}
{{- $existingClaim := "" -}}
{{- if and (kindIs "map" $vs) (hasKey $vs "existingClaim") -}}
{{-   $existingClaim = trim (toString (default "" $vs.existingClaim)) -}}
{{- end -}}
{{- if ne $existingClaim "" -}}csi-pvc{{- else -}}hostpath{{- end -}}
{{- end -}}

{{/*
Normalized runtime.volumeStore.mountPath (trimmed and cleaned).
*/}}
{{- define "fast-sandbox.volumeStoreMountPath" -}}
{{- $runtime := .Values.runtime | default dict -}}
{{- $vs := index $runtime "volumeStore" -}}
{{- $raw := "" -}}
{{- if and (kindIs "map" $vs) (hasKey $vs "mountPath") -}}
{{-   $raw = trim (toString (default "" $vs.mountPath)) -}}
{{- end -}}
{{- if eq $raw "" -}}
{{-   "" -}}
{{- else -}}
{{-   clean $raw -}}
{{- end -}}
{{- end -}}

{{/*
Directory mounted into firecracker-agent and janitor Pods for
runtime.volumeStore. In hostpath mode we mount the dedicated parent directory
(dir(mountPath)) with HostToContainer propagation rather than bind-mounting
the leaf mountpoint directly, because Linux rslave propagation only delivers
host remount events beneath a mounted parent — bind-mounting a FUSE mountpoint
directly traps already-running Pods on a dead superblock (ENOTCONN) after a
host FUSE restart or remount. In csi-pvc mode the RWX PVC is mounted directly
at mountPath.
*/}}
{{- define "fast-sandbox.volumeStoreHostMountPath" -}}
{{- $mountPath := include "fast-sandbox.volumeStoreMountPath" . -}}
{{- if eq (include "fast-sandbox.volumeStoreDeliveryMode" .) "hostpath" -}}
{{-   dir $mountPath -}}
{{- else -}}
{{-   $mountPath -}}
{{- end -}}
{{- end -}}

{{/*
Validate runtime.volumeStore configuration when enabled. Fails template
rendering cleanly on invalid mountPath, unknown driver, FUSE driver paired
with existingClaim, or a hostPath parent directory that is "/" or overlaps
runtime.stateRoot.
*/}}
{{- define "fast-sandbox.validateVolumeStore" -}}
{{- if eq (include "fast-sandbox.volumeStoreEnabled" .) "true" -}}
{{-   $runtime := .Values.runtime | default dict -}}
{{-   $vs := index $runtime "volumeStore" -}}
{{-   $rawMountPath := "" -}}
{{-   if hasKey $vs "mountPath" -}}
{{-     $rawMountPath = trim (toString (default "" $vs.mountPath)) -}}
{{-   end -}}
{{-   $mountPath := include "fast-sandbox.volumeStoreMountPath" . -}}
{{-   if or (eq $rawMountPath "") (not (hasPrefix "/" $rawMountPath)) (contains ".." $rawMountPath) (eq $mountPath "/") -}}
{{-     fail (printf "runtime.volumeStore.mountPath must be a non-empty absolute path without '..' (got %q)" $rawMountPath) -}}
{{-   end -}}
{{-   $driver := "auto" -}}
{{-   if hasKey $vs "driver" -}}
{{-     $driver = trim (toString (default "" $vs.driver)) -}}
{{-   end -}}
{{-   if not (has $driver (list "auto" "nfs4" "juicefs" "cephfs" "posix")) -}}
{{-     fail (printf "runtime.volumeStore.driver must be one of auto, nfs4, juicefs, cephfs, posix (got %q)" $driver) -}}
{{-   end -}}
{{-   $existingClaim := "" -}}
{{-   if hasKey $vs "existingClaim" -}}
{{-     $existingClaim = trim (toString (default "" $vs.existingClaim)) -}}
{{-   end -}}
{{-   if and (ne $existingClaim "") (eq $driver "juicefs") -}}
{{-     fail "runtime.volumeStore.existingClaim cannot be used with runtime.volumeStore.driver=juicefs (FUSE backends require host systemd mount with hostPath)" -}}
{{-   end -}}
{{-   if eq $existingClaim "" -}}
{{-     $hostParent := dir $mountPath -}}
{{-     $stateRoot := clean (trim (toString (default "/var/lib/fast-sandbox/firecracker" $runtime.stateRoot))) -}}
{{-     if or (eq $hostParent "/") (eq $hostParent ".") -}}
{{-       fail (printf "runtime.volumeStore.mountPath %q cannot live directly under '/' in hostPath mode; use a dedicated parent directory (for example \"/var/lib/fast-sandbox-volumes/store\") so HostToContainer propagates host remounts" $mountPath) -}}
{{-     end -}}
{{-     if or (eq $hostParent $stateRoot) (hasPrefix (printf "%s/" $hostParent) $stateRoot) (hasPrefix (printf "%s/" $stateRoot) $hostParent) -}}
{{-       fail (printf "runtime.volumeStore.mountPath %q parent directory %q overlaps runtime.stateRoot %q; use a dedicated parent directory (for example \"/var/lib/fast-sandbox-volumes/store\") so hostPath HostToContainer mounts propagate host remounts without overlapping stateRoot" $mountPath $hostParent $stateRoot) -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- end -}}
