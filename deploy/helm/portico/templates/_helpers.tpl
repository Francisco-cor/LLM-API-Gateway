{{/*
Chart name and fullname. Both are truncated to the Kubernetes name limit and
derive from the release, never from a hard-coded namespace.
*/}}
{{- define "portico.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "portico.fullname" -}}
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
Common labels. Selector labels are kept separate because Deployment and
Service selectors are immutable.
*/}}
{{- define "portico.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "portico.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: portico
app.kubernetes.io/component: gateway
{{- end }}

{{- define "portico.selectorLabels" -}}
app.kubernetes.io/name: {{ include "portico.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
OCI repository names are lowercase. Catch the release-breaking uppercase
GHCR reference before a bad manifest reaches a cluster.
*/}}
{{- define "portico.image" -}}
{{- if ne .Values.image.repository (lower .Values.image.repository) }}
{{- fail "image.repository must be lowercase (OCI/GHCR rejects uppercase repository names)" }}
{{- end }}
{{- if .Values.image.digest }}
{{- printf "%s@%s" .Values.image.repository (trimPrefix "@" .Values.image.digest) }}
{{- else }}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) }}
{{- end }}
{{- end }}

{{- define "portico.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "portico.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "portico.configMapName" -}}
{{- printf "%s-config" (include "portico.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "portico.adminServiceName" -}}
{{- printf "%s-admin" (include "portico.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
