{{/*
Common helpers for the distribution chart.
*/}}

{{- define "distribution.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "distribution.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "distribution.labels" -}}
app.kubernetes.io/name: {{ include "distribution.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "distribution.selectorLabels" -}}
app.kubernetes.io/name: {{ include "distribution.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "distribution.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "distribution.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
The Secret name for htpasswd auth. Either chart-managed (Option A) or
an existing user-provided one (Option B). Templates use this name to mount
the file regardless of which option was chosen.
*/}}
{{- define "distribution.htpasswdSecretName" -}}
{{- if and (eq .Values.auth.type "htpasswd") .Values.auth.htpasswd.existingSecretName -}}
{{- .Values.auth.htpasswd.existingSecretName -}}
{{- else -}}
{{- printf "%s-htpasswd" (include "distribution.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
HTTP secret resolution. Use the user-supplied value if set; otherwise emit a
random 32-char string and STORE it in a Secret so re-renders stay stable.
Note that lookup() returns nil during `helm template`, in which case we fall
back to genRandom — this means `helm template` outputs aren't bit-identical
across runs, but `helm install` and re-upgrade are stable because the Secret
persists between releases.
*/}}
{{- define "distribution.httpSecret" -}}
{{- if .Values.httpSecret -}}
{{- .Values.httpSecret -}}
{{- else -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace (printf "%s-http" (include "distribution.fullname" .)) -}}
{{- if and $existing $existing.data $existing.data.httpSecret -}}
{{- $existing.data.httpSecret | b64dec -}}
{{- else -}}
{{- randAlphaNum 32 -}}
{{- end -}}
{{- end -}}
{{- end -}}
