{{/*
Expand the name of the chart.
*/}}
{{- define "opensandbox-server.name" -}}
{{- default "opensandbox-server" .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "opensandbox-server.fullname" -}}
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
Chart name and version for labels.
*/}}
{{- define "opensandbox-server.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "opensandbox-server.labels" -}}
helm.sh/chart: {{ include "opensandbox-server.chart" . }}
{{ include "opensandbox-server.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: opensandbox-server
app.kubernetes.io/part-of: opensandbox
{{- end }}

{{/*
Selector labels
*/}}
{{- define "opensandbox-server.selectorLabels" -}}
app.kubernetes.io/name: {{ include "opensandbox-server.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Namespace to use
*/}}
{{- define "opensandbox-server.namespace" -}}
{{- if .Values.namespaceOverride }}
{{- .Values.namespaceOverride }}
{{- else }}
{{- print "opensandbox-system" }}
{{- end }}
{{- end }}

{{/*
ServiceAccount name (same as fullname, always created by chart)
*/}}
{{- define "opensandbox-server.serviceAccountName" -}}
{{- include "opensandbox-server.fullname" . }}
{{- end }}

{{/*
Server image tag resolution. When no tag is set, defaults to the
release-<appVersion> image tag published by the umbrella release pipeline.
Explicit tags pass through; plain semver keeps the legacy 'v' prefix.
*/}}
{{- define "opensandbox-server.serverImage" -}}
{{- $tag := .Values.server.image.tag | default (printf "release-%s" .Chart.AppVersion) }}
{{- $finalTag := $tag }}
{{- if and (not (hasPrefix "v" $tag)) (regexMatch "^[0-9]+\\.[0-9]+\\.[0-9]+" $tag) }}
{{- $finalTag = printf "v%s" $tag }}
{{- end }}
{{- printf "%s:%s" .Values.server.image.repository $finalTag }}
{{- end }}

{{/*
Image pull policy
*/}}
{{- define "opensandbox-server.imagePullPolicy" -}}
{{- .Values.server.image.pullPolicy | default "IfNotPresent" }}
{{- end }}

{{/* Validate file names for both ConfigMap keys and subPath mounts. */}}
{{- define "opensandbox-server.extraFiles.validate" -}}
{{- if and (hasKey .Values "extraFiles") (not (kindIs "map" .Values.extraFiles)) -}}
{{- fail "extraFiles: expected a mapping of file names to string content" -}}
{{- end -}}
{{- $serverFastpath := .Values.server.fastpath | default dict -}}
{{- range $name, $content := .Values.extraFiles -}}
{{- if or (eq $name "config.toml") (eq $name ".") (hasPrefix ".." $name) (gt (len $name) 253) (not (regexMatch "^[a-zA-Z0-9._-]+$" $name)) -}}
{{- fail (printf "extraFiles: invalid file name %q; use a single ConfigMap key other than config.toml, . or a name starting with .." $name) -}}
{{- end -}}
{{- if and (eq $name "fastpath-ca") $serverFastpath.caConfigMap -}}
{{- fail "extraFiles: fastpath-ca is reserved when server.fastpath.caConfigMap is set" -}}
{{- end -}}
{{- if not (kindIs "string" $content) -}}
{{- fail (printf "extraFiles: content for %q must be a string" $name) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Preserve the existing checksum when extraFiles is empty. JSON sorts map keys. */}}
{{- define "opensandbox-server.configChecksum" -}}
{{- $config := printf "%s%s" .Values.configToml (include "opensandbox-server.ingressConfigToml" .) -}}
{{- if .Values.extraFiles -}}
{{- $config = printf "%s\n%s" $config (toJson .Values.extraFiles) -}}
{{- end -}}
{{- $config | sha256sum -}}
{{- end -}}

{{/*
RBAC apiVersion
*/}}
{{- define "opensandbox-server.rbac.apiVersion" -}}
{{- if .Capabilities.APIVersions.Has "rbac.authorization.k8s.io/v1" }}
{{- print "rbac.authorization.k8s.io/v1" }}
{{- else }}
{{- print "rbac.authorization.k8s.io/v1beta1" }}
{{- end }}
{{- end }}

{{/*
ClusterRole/Role name for server
*/}}
{{- define "opensandbox-server.roleName" -}}
{{- include "opensandbox-server.fullname" . }}-role
{{- end }}

{{/*
Target ServiceAccount name for FastPath TokenRequest minting.
*/}}
{{- define "opensandbox-server.tokenMinterServiceAccountName" -}}
{{- $tokenMinter := ((.Values.rbac | default dict).tokenMinter | default dict) -}}
{{- if $tokenMinter.serviceAccountName -}}
{{- $tokenMinter.serviceAccountName -}}
{{- else -}}
{{- include "opensandbox-server.serviceAccountName" . -}}
{{- end -}}
{{- end }}

{{/*
Least-privilege workload rules shared by ClusterRole and namespace-scoped Role.
*/}}
{{- define "opensandbox-server.rbac.workloadRules" }}
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "patch"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["create", "delete", "get"]
  - apiGroups: [""]
    resources: ["persistentvolumeclaims"]
    verbs: ["create", "delete", "get", "list", "patch"]
  - apiGroups: [""]
    resources: ["nodes"]
    verbs: ["get", "list"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["warmmappings"]
    verbs: ["get", "list", "create", "delete"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["batchsandboxes"]
    verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["batchsandboxes/status"]
    verbs: ["get"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["pools"]
    verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["pools/status"]
    verbs: ["get"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["sandboxsnapshots"]
    verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
  - apiGroups: ["sandbox.opensandbox.io"]
    resources: ["sandboxsnapshots/status"]
    verbs: ["get"]
  - apiGroups: ["agents.x-k8s.io"]
    resources: ["sandboxes"]
    verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
  - apiGroups: ["agents.x-k8s.io"]
    resources: ["sandboxes/status"]
    verbs: ["get"]
  - apiGroups: ["sandbox.fast.io"]
    resources: ["sandboxes"]
    verbs: ["get", "list", "watch", "patch"]
  - apiGroups: ["sandbox.fast.io"]
    resources: ["sandboxpools"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["sandbox.fast.io"]
    resources: ["sandboxtemplates"]
    verbs: ["create", "delete", "get", "list", "watch"]
  - apiGroups: ["sandbox.fast.io"]
    resources: ["sandboxsnapshots"]
    verbs: ["get", "list", "watch"]
{{- end }}

{{/*
Target workload namespaces for namespace-scoped RBAC (rbac.clusterScoped=false).
Uses rbac.workloadNamespaces when provided; otherwise scans configToml for
[kubernetes].namespace (or root-level kubernetes.namespace) across standard TOML
quoting/whitespace/comment forms, or falls back to "default" (matching
KubernetesSandboxService when kubernetes.namespace is omitted or empty).
*/}}
{{- define "opensandbox-server.workloadNamespaces" -}}
{{- $rbac := .Values.rbac | default dict -}}
{{- $explicit := $rbac.workloadNamespaces | default list -}}
{{- if gt (len $explicit) 0 -}}
{{- uniq $explicit | toJson -}}
{{- else -}}
{{- $toml := .Values.configToml | default "" -}}
{{- $section := "" -}}
{{- $resolvedNs := "" -}}
{{- $hasNsAssignment := false -}}
{{- range $rawLine := splitList "\n" $toml -}}
{{- $line := trimSuffix "\r" $rawLine -}}
{{- if not (regexMatch "^[[:space:]]*(#.*)?$" $line) -}}
{{- if regexMatch "^[[:space:]]*\\[\\[?[[:space:]]*[^\\]]+[[:space:]]*\\]\\]?[[:space:]]*(#.*)?$" $line -}}
{{- $hdr := regexReplaceAll "^[[:space:]]*\\[\\[?[[:space:]]*([^\\]]+?)[[:space:]]*\\]\\]?[[:space:]]*(#.*)?$" $line "${1}" | trim -}}
{{- $hdr = regexReplaceAll "^[\"']([^\"']+)[\"']$" $hdr "${1}" -}}
{{- $section = $hdr -}}
{{- else -}}
{{- $rhs := "" -}}
{{- if and (eq $section "kubernetes") (regexMatch "^[[:space:]]*([\"']namespace[\"']|namespace)[[:space:]]*=" $line) -}}
{{- $hasNsAssignment = true -}}
{{- $rhs = regexReplaceAll "^[[:space:]]*(?:[\"']namespace[\"']|namespace)[[:space:]]*=[[:space:]]*(.*)$" $line "${1}" | trim -}}
{{- else if and (eq $section "") (regexMatch "^[[:space:]]*([\"']kubernetes[\"']|kubernetes)[[:space:]]*\\.[[:space:]]*([\"']namespace[\"']|namespace)[[:space:]]*=" $line) -}}
{{- $hasNsAssignment = true -}}
{{- $rhs = regexReplaceAll "^[[:space:]]*(?:[\"']kubernetes[\"']|kubernetes)[[:space:]]*\\.[[:space:]]*(?:[\"']namespace[\"']|namespace)[[:space:]]*=[[:space:]]*(.*)$" $line "${1}" | trim -}}
{{- end -}}
{{- if ne $rhs "" -}}
{{- if regexMatch "^\"([^\"\\\\]*)\"[[:space:]]*(#.*)?$" $rhs -}}
{{- $resolvedNs = regexReplaceAll "^\"([^\"\\\\]*)\"[[:space:]]*(#.*)?$" $rhs "${1}" | trim -}}
{{- else if regexMatch "^'([^']*)'[[:space:]]*(#.*)?$" $rhs -}}
{{- $resolvedNs = regexReplaceAll "^'([^']*)'[[:space:]]*(#.*)?$" $rhs "${1}" | trim -}}
{{- else -}}
{{- fail "rbac.workloadNamespaces must be set explicitly when [kubernetes].namespace in configToml uses escapes, inline tables, or multi-line strings" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $hasNsAssignment (ne $resolvedNs "") -}}
{{- list $resolvedNs | toJson -}}
{{- else -}}
{{- list "default" | toJson -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Render [ingress] TOML block from server.gateway.
When server.gateway.enabled=true: mode=gateway + gateway.address + gateway.route.mode; otherwise mode=direct.
If configToml already defines an [ingress] section:
- server.gateway.enabled=true fails fast to prevent duplicate TOML tables;
- server.gateway.enabled=false omits the default block so user configToml wins cleanly.
*/}}
{{- define "opensandbox-server.ingressConfigToml" -}}
{{- if and .Values.server.gateway.secureAccess.keys .Values.server.gateway.secureAccess.existingSecret }}
{{- fail "server.gateway.secureAccess: set either keys or existingSecret, not both" }}
{{- end }}
{{- $hasIngressSection := regexMatch "(?m)^[[:space:]]*(\\[[[:space:]]*[\"']?ingress([[:space:]]*\\.|[\"']?[[:space:]]*\\])|[\"']?ingress[\"']?[[:space:]]*\\.)" (.Values.configToml | default "") -}}
{{- if and .Values.server.gateway.enabled $hasIngressSection }}
{{- fail "configToml already defines an [ingress] section; remove [ingress] from configToml when server.gateway.enabled=true, or set server.gateway.enabled=false" }}
{{- end }}
{{- if not $hasIngressSection }}
[ingress]
mode = {{ .Values.server.gateway.enabled | ternary "gateway" "direct" | quote }}
{{- if .Values.server.gateway.enabled }}

gateway.address = {{ .Values.server.gateway.host | quote }}
gateway.route.mode = {{ .Values.server.gateway.gatewayRouteMode | quote }}
{{- end }}
{{- if and .Values.server.gateway.enabled .Values.server.gateway.secureAccess.keys }}

[ingress.secure_access]
active_key = {{ .Values.server.gateway.secureAccess.activeKey | quote }}
{{- range .Values.server.gateway.secureAccess.keys }}
[[ingress.secure_access.keys]]
key_id = {{ .key_id | quote }}
key = {{ .key | quote }}
{{- end }}
{{- end }}

{{- end }}
{{- end }}


