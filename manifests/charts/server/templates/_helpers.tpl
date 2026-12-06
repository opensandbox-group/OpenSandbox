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
ClusterRole name for server
*/}}
{{- define "opensandbox-server.roleName" -}}
{{- include "opensandbox-server.fullname" . }}-role
{{- end }}

{{/*
Render [ingress] TOML block from server.gateway.
When server.gateway.enabled=true: mode=gateway + gateway.address + gateway.route.mode; otherwise mode=direct.
*/}}
{{- define "opensandbox-server.ingressConfigToml" -}}
{{- if and .Values.server.gateway.secureAccess.keys .Values.server.gateway.secureAccess.existingSecret }}
{{- fail "server.gateway.secureAccess: set either keys or existingSecret, not both" }}
{{- end }}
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

{{/*
Return the [server].port value from configToml, or an empty string when the
section or key is absent. Supports quoted integers and inline comments.
*/}}
{{- define "opensandbox-server.configTomlServerPort" -}}
{{- $port := "" -}}
{{- $inServer := false -}}
{{- range $line := splitList "\n" .Values.configToml -}}
{{- $trimmed := trim $line -}}
{{- if regexMatch "^\\[" $trimmed -}}
{{- $inServer = eq (trim (regexReplaceAll "^\\[\\s*|\\s*\\].*$" $trimmed "")) "server" -}}
{{- else if and $inServer (regexMatch "^port\\s*=" $trimmed) -}}
{{- $value := trim (regexReplaceAll "^port\\s*=\\s*" $trimmed "") -}}
{{- $value = trim (regexReplaceAll "#.*$" $value "") -}}
{{- $value = trimAll "\"'" $value -}}
{{- $value = replace "_" "" $value -}}
{{- $value = trim (regexReplaceAll "^\\+" $value "") -}}
{{- $port = $value -}}
{{- end -}}
{{- end -}}
{{- $port -}}
{{- end -}}

{{/*
Fail the render when server.port and configToml [server].port disagree. The
server only listens on the TOML value, while the Service and probes follow the
named container port, so a mismatch would silently break rollout health.
*/}}
{{- define "opensandbox-server.validateServerPort" -}}
{{- $serverPort := toString .Values.server.port -}}
{{- if not (regexMatch "^[0-9]+$" $serverPort) -}}
{{- fail (printf "server.port must be a non-negative integer, got %q" $serverPort) -}}
{{- end -}}
{{- $configPort := include "opensandbox-server.configTomlServerPort" . -}}
{{- if not $configPort -}}
{{- fail "configToml must define [server].port; set server.port and configToml [server].port to the same value" -}}
{{- end -}}
{{- if not (regexMatch "^[0-9]+$" $configPort) -}}
{{- fail (printf "configToml [server].port must be a non-negative integer, got %q" $configPort) -}}
{{- end -}}
{{- if ne (int $serverPort) (int $configPort) -}}
{{- fail (printf "server.port (%d) does not match configToml [server].port (%d); set both to the same value" (int $serverPort) (int $configPort)) -}}
{{- end -}}
{{- end -}}
