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

{{/*
Haven refuses a keys file anyone but its owner can read (mode 0600), and
Kubernetes mounts secret files owned by root. So an init container copies
the file into a folder of the pod's own, owned by the program's user.
Call with (list . "/target/dir").
*/}}
{{- define "haven.keysInit" -}}
{{- $root := index . 0 -}}
- name: keys
  image: {{ include "haven.image" $root }}
  imagePullPolicy: {{ $root.Values.image.pullPolicy }}
  command: [/bin/sh, -c, "umask 077 && cp /keys-src/secrets.json {{ index . 1 }}/secrets.json"]
  securityContext: {{- include "haven.containerSecurity" $root | nindent 4 }}
  volumeMounts:
    - {name: keys-src, mountPath: /keys-src, readOnly: true}
    - {name: {{ index . 2 }}, mountPath: {{ index . 1 }}}
{{- end -}}

{{- define "haven.keysVolumes" -}}
- name: keys-src
  secret: {secretName: {{ include "haven.fullname" . }}-keys, defaultMode: 0440}
- {name: keys, emptyDir: {medium: Memory, sizeLimit: 1Mi}}
{{- end -}}
