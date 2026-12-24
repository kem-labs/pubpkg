{{- define "pubpkg.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "pubpkg.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "pubpkg.selectorLabels" -}}
app.kubernetes.io/name: {{ include "pubpkg.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "pubpkg.labels" -}}
{{ include "pubpkg.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{/* Whether a volume is needed: for a SQLite database or fs storage. */}}
{{- define "pubpkg.needsVolume" -}}
{{- if or (eq .Values.database.driver "sqlite") (eq .Values.storage.driver "fs") -}}true{{- end -}}
{{- end -}}

{{- define "pubpkg.validate" -}}
{{- if not .Values.publicURL -}}
{{- fail "publicURL is required: the address people use, such as https://pub.example.com" -}}
{{- end -}}
{{- if and (gt (int .Values.replicaCount) 1) (include "pubpkg.needsVolume" .) -}}
{{- fail "replicaCount above 1 needs database.driver=postgres and storage.driver=s3" -}}
{{- end -}}
{{- if and (eq .Values.database.driver "postgres") (not .Values.existingSecret) -}}
{{- fail "database.driver=postgres needs existingSecret with the key PUBPKG_DATABASE_URL" -}}
{{- end -}}
{{- if and (eq .Values.storage.driver "s3") (not .Values.storage.s3.bucket) -}}
{{- fail "storage.driver=s3 needs storage.s3.bucket" -}}
{{- end -}}
{{- end -}}
