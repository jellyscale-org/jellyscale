{{- define "jellyscale.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "jellyscale.fullname" -}}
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

{{- define "jellyscale.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "jellyscale.selectorLabels" -}}
app.kubernetes.io/name: {{ include "jellyscale.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "jellyscale.labels" -}}
{{ include "jellyscale.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ include "jellyscale.chart" . }}
{{- end -}}

{{- define "jellyscale.scalar" -}}
{{- if kindIs "float64" . -}}
  {{- if eq . (floor .) -}}
    {{- printf "%.0f" . -}}
  {{- else -}}
    {{- . -}}
  {{- end -}}
{{- else if or (kindIs "int" .) (kindIs "int64" .) -}}
  {{- printf "%d" . -}}
{{- else -}}
  {{- . -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.publicAddress" -}}
{{- if .Values.publicAddress -}}
{{- .Values.publicAddress -}}
{{- else -}}
{{- printf "https://%s" .Values.ingress.host -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.databaseHost" -}}
{{- if .Values.database.host -}}
{{- .Values.database.host -}}
{{- else if .Values.database.cnpg.enabled -}}
{{- printf "%s-db-rw" (include "jellyscale.fullname" .) -}}
{{- else -}}
{{- fail "database.host is required when database.cnpg.enabled is false" -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.databaseSecret" -}}
{{- if .Values.database.existingSecret -}}
{{- .Values.database.existingSecret -}}
{{- else if .Values.database.cnpg.enabled -}}
{{- printf "%s-db-app" (include "jellyscale.fullname" .) -}}
{{- else -}}
{{- fail "database.existingSecret is required when database.cnpg.enabled is false" -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.databaseCASecret" -}}
{{- if .Values.database.caSecret -}}
{{- .Values.database.caSecret -}}
{{- else if .Values.database.cnpg.enabled -}}
{{- printf "%s-db-ca" (include "jellyscale.fullname" .) -}}
{{- else -}}
{{- "" -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.filmsClaimName" -}}
{{- default (printf "%s-films" (include "jellyscale.fullname" .)) .Values.storage.filesystem.films.existingClaim -}}
{{- end -}}

{{- define "jellyscale.madeClaimName" -}}
{{- default (printf "%s-made" (include "jellyscale.fullname" .)) .Values.storage.filesystem.made.existingClaim -}}
{{- end -}}

{{- define "jellyscale.scalerSecretName" -}}
{{- default (printf "%s-scaler-password" (include "jellyscale.fullname" .)) .Values.autoscaling.existingSecret -}}
{{- end -}}

{{- define "jellyscale.scalerDatabaseHost" -}}
{{- if .Values.autoscaling.databaseHost -}}
{{- .Values.autoscaling.databaseHost -}}
{{- else if and .Values.database.cnpg.enabled (not .Values.database.host) -}}
{{- printf "%s-db-rw.%s.svc" (include "jellyscale.fullname" .) .Release.Namespace -}}
{{- else -}}
{{- include "jellyscale.databaseHost" . -}}
{{- end -}}
{{- end -}}

{{- define "jellyscale.scalerSSLMode" -}}
{{- default (default "verify-full" .Values.database.tls) .Values.autoscaling.sslmode -}}
{{- end -}}

{{- define "jellyscale.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 1000
runAsGroup: 1000
fsGroup: 1000
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- define "jellyscale.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}

{{- define "jellyscale.metricsAnnotations" -}}
{{- if and .Values.metrics.enabled .Values.metrics.annotations -}}
prometheus.io/scrape: "true"
prometheus.io/path: /metrics
prometheus.io/port: {{ .Values.metrics.port | quote }}
{{- end -}}
{{- end -}}

{{- define "jellyscale.s3Env" -}}
{{- if eq .Values.storage.mode "s3" -}}
- name: JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ .Values.storage.s3.films.existingSecret | quote }}
      key: {{ .Values.storage.s3.films.accessKeyIdKey | quote }}
- name: JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.storage.s3.films.existingSecret | quote }}
      key: {{ .Values.storage.s3.films.secretAccessKeyKey | quote }}
- name: JELLYSCALE_LOCATION_MADE_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ .Values.storage.s3.made.existingSecret | quote }}
      key: {{ .Values.storage.s3.made.accessKeyIdKey | quote }}
- name: JELLYSCALE_LOCATION_MADE_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.storage.s3.made.existingSecret | quote }}
      key: {{ .Values.storage.s3.made.secretAccessKeyKey | quote }}
{{- end -}}
{{- end -}}

{{- define "jellyscale.madeS3Env" -}}
{{- if eq .Values.storage.mode "s3" -}}
- name: JELLYSCALE_LOCATION_MADE_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ .Values.storage.s3.made.existingSecret | quote }}
      key: {{ .Values.storage.s3.made.accessKeyIdKey | quote }}
- name: JELLYSCALE_LOCATION_MADE_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.storage.s3.made.existingSecret | quote }}
      key: {{ .Values.storage.s3.made.secretAccessKeyKey | quote }}
{{- end -}}
{{- end -}}

{{- define "jellyscale.madeVolumeMounts" -}}
{{- if eq .Values.storage.mode "filesystem" -}}
- name: made
  mountPath: {{ .Values.storage.filesystem.made.path }}
{{- end -}}
{{- end -}}

{{- define "jellyscale.madeVolumes" -}}
{{- if eq .Values.storage.mode "filesystem" -}}
- name: made
  persistentVolumeClaim:
    claimName: {{ include "jellyscale.madeClaimName" . | quote }}
{{- end -}}
{{- end -}}

{{- define "jellyscale.storageVolumeMounts" -}}
{{- if eq .Values.storage.mode "filesystem" -}}
- name: films
  mountPath: {{ .Values.storage.filesystem.films.path }}
  readOnly: true
- name: made
  mountPath: {{ .Values.storage.filesystem.made.path }}
{{- end -}}
{{- end -}}

{{- define "jellyscale.storageVolumes" -}}
{{- if eq .Values.storage.mode "filesystem" -}}
- name: films
  persistentVolumeClaim:
    claimName: {{ include "jellyscale.filmsClaimName" . | quote }}
    readOnly: true
- name: made
  persistentVolumeClaim:
    claimName: {{ include "jellyscale.madeClaimName" . | quote }}
{{- end -}}
{{- end -}}
