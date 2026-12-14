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
One field of config.registrationTokenSecret as a string, or the default when it is absent. Takes
(list $ctx field default). Fails when config.registrationTokenSecret is not a map. A number in a
values file (an unquoted all-digit name) is a float64 after YAML parsing, which toString would print
in exponent form (1.2345678e+07), so whole numbers are printed as integers.
*/}}
{{- define "mkonnect.registrationTokenSecret.field" -}}
{{- $ctx := index . 0 -}}
{{- $ref := dig "registrationTokenSecret" dict ($ctx.Values.config | default dict) | default dict -}}
{{- if not (kindIs "map" $ref) -}}
{{- fail "config.registrationTokenSecret must be a map with `name` and `key`, for example --set config.registrationTokenSecret.name=my-secret" -}}
{{- end -}}
{{- $v := dig (index . 1) (index . 2) $ref -}}
{{- if and (kindIs "float64" $v) (eq $v (floor $v)) -}}
{{- $v | int64 -}}
{{- else -}}
{{- $v | toString -}}
{{- end -}}
{{- end }}

{{/*
The existing Secret that holds the connector's one-time registration token
(config.registrationTokenSecret.name), or empty when the token is not taken from one. Read with
`dig` so a release whose stored values predate the setting (helm upgrade --reuse-values on Helm 3)
renders as before.
*/}}
{{- define "mkonnect.registrationTokenSecret.name" -}}
{{- include "mkonnect.registrationTokenSecret.field" (list . "name" "") -}}
{{- end }}

{{/*
The key within that Secret (config.registrationTokenSecret.key). Fails the render when the Secret is
named and the key is empty.
*/}}
{{- define "mkonnect.registrationTokenSecret.key" -}}
{{- $key := include "mkonnect.registrationTokenSecret.field" (list . "key" "registration-token") -}}
{{- required "config.registrationTokenSecret.key is required when config.registrationTokenSecret.name is set" $key -}}
{{- end }}

{{/*
Directory the registration token Secret is mounted at. A sibling of the credentials mount
(/etc/mkonnect) and of the CA bundle mount, never nested in either.
*/}}
{{- define "mkonnect.registrationTokenMountPath" -}}
/etc/mkonnect-registration-token
{{- end }}

{{/*
Whether two cleaned absolute mount paths overlap, in either direction: equal, one nested under the
other, or either one "/" (which contains every path). Takes (list a b); prints "true" or nothing.
*/}}
{{- define "mkonnect.mountPathsOverlap" -}}
{{- $a := index . 0 -}}
{{- $b := index . 1 -}}
{{- if or (eq $a $b) (eq $a "/") (eq $b "/") (hasPrefix (printf "%s/" $a) $b) (hasPrefix (printf "%s/" $b) $a) -}}
true
{{- end -}}
{{- end }}
