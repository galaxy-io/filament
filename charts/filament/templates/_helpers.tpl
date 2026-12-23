{{- define "filament.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filament.fullname" -}}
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

{{- define "filament.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filament.labels" -}}
helm.sh/chart: {{ include "filament.chart" . }}
{{ include "filament.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: filament
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "filament.podLabels" -}}
app.kubernetes.io/part-of: filament
{{- with .Values.podLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "filament.namespace" -}}
{{- .Values.namespaceOverride | default .Release.Namespace -}}
{{- end -}}

{{- define "filament.selectorLabels" -}}
app.kubernetes.io/name: {{ include "filament.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}


{{- define "filament.controlPlane.fullname" -}}
{{- printf "%s-control-plane" (include "filament.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filament.controlPlane.labels" -}}
{{ include "filament.labels" . }}
app.kubernetes.io/component: control-plane
{{- end -}}

{{- define "filament.controlPlane.selectorLabels" -}}
{{ include "filament.selectorLabels" . }}
app.kubernetes.io/component: control-plane
{{- end -}}

{{- define "filament.controlPlane.serviceAccountName" -}}
{{- .Values.controlPlane.serviceAccount.name | default (include "filament.controlPlane.fullname" .) -}}
{{- end -}}


{{- define "filament.worker.fullname" -}}
{{- printf "%s-worker" (include "filament.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filament.worker.labels" -}}
{{ include "filament.labels" . }}
app.kubernetes.io/component: worker
{{- end -}}

{{- define "filament.worker.selectorLabels" -}}
{{ include "filament.selectorLabels" . }}
app.kubernetes.io/component: worker
{{- end -}}

{{- define "filament.worker.serviceAccountName" -}}
{{- .Values.worker.serviceAccount.name | default (include "filament.worker.fullname" .) -}}
{{- end -}}


{{/* User's existingSecret, else the chart's own Secret. */}}
{{- define "filament.secretName" -}}
{{- .Values.existingSecret | default (printf "%s-secret" (include "filament.fullname" .)) -}}
{{- end -}}

{{/* Takes Keycloak values so the parent and subchart share the same name. */}}
{{- define "filament.keycloak.secretName" -}}
{{- .Values.existingSecret | default (printf "%s-keycloak-auth" .Release.Name) -}}
{{- end -}}

{{/* Secret the vendored provider mints its own admin token into during setup,
     named after its machine user. Empty against an external provider, where the
     token is supplied through the chart Secret instead. */}}
{{- define "filament.auth.mintedPatSecret" -}}
{{- if and .Values.auth.enabled (eq .Values.auth.type "zitadel") .Values.zitadel.enabled -}}
{{- $machine := dig "zitadel" "configmapConfig" "FirstInstance" "Org" "Machine" "Machine" (dict) .Values.zitadel -}}
{{- printf "%s-pat" (default "iam-admin" $machine.Username) -}}
{{- end -}}
{{- end -}}

{{- define "filament.server.fullname" -}}
{{- printf "%s-server" (include "filament.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filament.server.labels" -}}
{{ include "filament.labels" . }}
app.kubernetes.io/component: server
{{- end -}}

{{- define "filament.server.selectorLabels" -}}
{{ include "filament.selectorLabels" . }}
app.kubernetes.io/component: server
{{- end -}}

{{- define "filament.server.serviceAccountName" -}}
{{- .Values.server.serviceAccount.name | default (include "filament.server.fullname" .) -}}
{{- end -}}

{{- define "filament.webhook.fullname" -}}
{{- printf "%s-webhook" (include "filament.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filament.otelResourceAttributes" -}}
{{- $pairs := list -}}
{{- range $key, $value := . -}}
{{- $pairs = append $pairs (printf "%s=%s" $key (toString $value | replace "%" "%25" | replace "," "%2C")) -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end -}}

{{- define "filament.alchemyToken.enabled" -}}
{{- if and .Values.alchemy.tokenAudience .Values.alchemy.serverUrl -}}true{{- end -}}
{{- end -}}

{{- define "filament.alchemyToken.volume" -}}
- name: alchemy-token
  projected:
    sources:
      - serviceAccountToken:
          audience: {{ .Values.alchemy.tokenAudience | quote }}
          expirationSeconds: 3600
          path: token
{{- end -}}

{{- define "filament.alchemyToken.mount" -}}
- name: alchemy-token
  mountPath: /var/run/secrets/alchemy
  readOnly: true
{{- end -}}

{{- define "filament.encryptionKeys.enabled" -}}
{{- if and (eq .Values.secrets.type "datastore") .Values.secrets.datastore.keysSecret -}}true{{- end -}}
{{- end -}}

{{- define "filament.encryptionKeys.volume" -}}
- name: encryption-keys
  secret:
    secretName: {{ .Values.secrets.datastore.keysSecret }}
{{- end -}}

{{- define "filament.encryptionKeys.mount" -}}
- name: encryption-keys
  mountPath: /etc/filament/encryption-keys
  readOnly: true
{{- end -}}
