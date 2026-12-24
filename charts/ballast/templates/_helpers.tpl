{{/*
Chart name, used for the app.kubernetes.io/name label and the webhook objectSelector.
*/}}
{{- define "ballast.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Base name for all resources. Deliberately independent of the release name: the
MutatingWebhookConfiguration and ClusterRole are cluster-scoped and the binary is
told every name through flags, so the default must be exactly "ballast".
Truncated to 40 characters so "<fullname>-webhook-cert" stays a valid name.
*/}}
{{- define "ballast.fullname" -}}
{{- default .Chart.Name .Values.fullnameOverride | trunc 40 | trimSuffix "-" }}
{{- end }}

{{- define "ballast.webhookServiceName" -}}
{{- printf "%s-webhook" (include "ballast.fullname" .) }}
{{- end }}

{{- define "ballast.metricsServiceName" -}}
{{- printf "%s-metrics" (include "ballast.fullname" .) }}
{{- end }}

{{- define "ballast.leaseName" -}}
{{- printf "%s-leader" (include "ballast.fullname" .) }}
{{- end }}

{{- define "ballast.certSecretName" -}}
{{- printf "%s-webhook-cert" (include "ballast.fullname" .) }}
{{- end }}

{{/*
Name of the MutatingWebhookConfiguration (also used in ClusterRole resourceNames
and the --webhook-config-name flag).
*/}}
{{- define "ballast.webhookConfigName" -}}
{{- include "ballast.fullname" . }}
{{- end }}

{{- define "ballast.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "ballast.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- required "serviceAccount.name is required when serviceAccount.create is false" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "ballast.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "ballast.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ballast.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "ballast.labels" -}}
helm.sh/chart: {{ include "ballast.chart" . }}
{{ include "ballast.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: ballast
{{- end }}

{{/*
Container image reference. image.tag is required; image.digest, when set, pins the
pull to repository@digest.
*/}}
{{- define "ballast.image" -}}
{{- $tag := required "image.tag is required: set it to the Ballast image tag to deploy, e.g. --set image.tag=v0.1.0" .Values.image.tag -}}
{{- if .Values.image.digest -}}
{{- if not (hasPrefix "sha256:" .Values.image.digest) -}}
{{- fail (printf "image.digest must start with \"sha256:\", got %q" .Values.image.digest) -}}
{{- end -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (toString $tag) -}}
{{- end -}}
{{- end }}

{{/*
Validated --existing-affinity-provisioner value.
*/}}
{{- define "ballast.existingAffinityProvisioner" -}}
{{- $p := toString .Values.controller.existingAffinityProvisioner -}}
{{- if not (has $p (list "eks" "karpenter")) -}}
{{- fail (printf "controller.existingAffinityProvisioner must be \"eks\" or \"karpenter\", got %q" $p) -}}
{{- end -}}
{{- $p -}}
{{- end }}

{{/*
Validated webhook.tls.mode value ("self-managed" or "external").
*/}}
{{- define "ballast.webhookTLSMode" -}}
{{- $tls := (.Values.webhook.tls | default dict) -}}
{{- $mode := toString (default "self-managed" $tls.mode) -}}
{{- if not (has $mode (list "self-managed" "external")) -}}
{{- fail (printf "webhook.tls.mode must be \"self-managed\" or \"external\", got %q" $mode) -}}
{{- end -}}
{{- $mode -}}
{{- end }}

{{/*
External webhook TLS Secret name. Fails rendering if empty when mode is external.
*/}}
{{- define "ballast.externalTLSSecretName" -}}
{{- $tls := (.Values.webhook.tls | default dict) -}}
{{- required "webhook.tls.secretName is required when webhook.tls.mode is \"external\"" $tls.secretName -}}
{{- end }}

{{/*
Username of Ballast's ServiceAccount as the API server sees it; the admission
policies match requests from exactly this user.
*/}}
{{- define "ballast.serviceAccountUser" -}}
{{- printf "system:serviceaccount:%s:%s" .Release.Namespace (include "ballast.serviceAccountName" .) }}
{{- end }}

{{- define "ballast.metricsReaderName" -}}
{{- printf "%s-metrics-reader" (include "ballast.fullname" .) }}
{{- end }}

{{/*
GOMEMLIMIT value. goMemLimit wins when set; otherwise 90% of
resources.limits.memory when that is written in Mi or Gi; otherwise nothing
(no memory limit). Any other unit fails rendering so the value is never silently
missing.
*/}}
{{- define "ballast.goMemLimit" -}}
{{- $explicit := toString (default "" .Values.goMemLimit) -}}
{{- if $explicit -}}
{{- $explicit -}}
{{- else -}}
{{- $limit := toString (dig "limits" "memory" "" (.Values.resources | default dict)) -}}
{{- if regexMatch "^[0-9]+Mi$" $limit -}}
{{- printf "%dMiB" (div (mul (trimSuffix "Mi" $limit | int64) 9) 10) -}}
{{- else if regexMatch "^[0-9]+Gi$" $limit -}}
{{- printf "%dMiB" (div (mul (trimSuffix "Gi" $limit | int64) 9216) 10) -}}
{{- else if $limit -}}
{{- fail (printf "cannot derive GOMEMLIMIT from resources.limits.memory %q (only Mi and Gi are understood); set goMemLimit explicitly, e.g. \"460MiB\"" $limit) -}}
{{- end -}}
{{- end -}}
{{- end }}
