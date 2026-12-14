{{/*
Expand the name of the chart.
*/}}
{{- define "mkonnect.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "mkonnect.fullname" -}}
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
Common labels
*/}}
{{- define "mkonnect.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "mkonnect.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "mkonnect.selectorLabels" -}}
app.kubernetes.io/name: {{ include "mkonnect.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Service account name
*/}}
{{- define "mkonnect.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "mkonnect.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
The existing Secret that holds the connector's one-time registration token
(config.registrationTokenSecret.name), or empty when the token is not taken from one. Read with
`dig` so a release whose stored values predate the setting (helm upgrade --reuse-values on Helm 3)
renders as before.
*/}}
{{- define "mkonnect.registrationTokenSecret.name" -}}
{{- dig "registrationTokenSecret" "name" "" (.Values.config | default dict) | toString -}}
{{- end }}

{{/*
The key within that Secret (config.registrationTokenSecret.key). Fails the render when the Secret is
named and the key is empty.
*/}}
{{- define "mkonnect.registrationTokenSecret.key" -}}
{{- $key := dig "registrationTokenSecret" "key" "registration-token" (.Values.config | default dict) | toString -}}
{{- required "config.registrationTokenSecret.key is required when config.registrationTokenSecret.name is set" $key -}}
{{- end }}

{{/*
Directory the registration token Secret is mounted at. A sibling of the credentials mount
(/etc/mkonnect) and of the CA bundle mount, never nested in either.
*/}}
{{- define "mkonnect.registrationTokenMountPath" -}}
/etc/mkonnect-registration-token
{{- end }}
