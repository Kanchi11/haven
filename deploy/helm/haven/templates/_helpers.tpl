{{- define "haven.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}{{ .Release.Name | trunc 50 | trimSuffix "-" }}{{- else -}}{{ printf "%s-%s" .Release.Name .Chart.Name | trunc 50 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{- define "haven.labels" -}}
app.kubernetes.io/name: haven
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "haven.selector" -}}
app.kubernetes.io/name: haven
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "haven.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}

{{- define "haven.cpURL" -}}
http://{{ include "haven.fullname" . }}-control-plane:8090
{{- end -}}

{{/* The database URL, from the chart's Postgres or the user's. */}}
{{- define "haven.dbEnv" -}}
- name: HAVEN_POSTGRES
  valueFrom:
    secretKeyRef:
{{- if .Values.postgres.existingSecret }}
      name: {{ .Values.postgres.existingSecret }}
{{- else }}
      name: {{ include "haven.fullname" . }}-db
{{- end }}
      key: url
{{- end -}}

{{- define "haven.podSecurity" -}}
runAsNonRoot: true
runAsUser: 10001
runAsGroup: 10001
fsGroup: 10001   # mounted keys are group-readable by this group
seccompProfile: {type: RuntimeDefault}
{{- end -}}

{{- define "haven.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end -}}
