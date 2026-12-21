{{/*
Common helpers.
*/}}

{{- define "cfzt-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cfzt-operator.fullname" -}}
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

{{- define "cfzt-operator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cfzt-operator.labels" -}}
helm.sh/chart: {{ include "cfzt-operator.chart" . }}
{{ include "cfzt-operator.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "cfzt-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "cfzt-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "cfzt-operator.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "cfzt-operator.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "cfzt-operator.namespace" -}}
{{- default .Release.Namespace .Values.namespace -}}
{{- end -}}

{{- define "cfzt-operator.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}

{{- define "cfzt-operator.readinessGateResources" -}}
{{- $entries := .Values.readinessGates.allowedResources -}}
{{- if not (or (kindIs "slice" $entries) (kindIs "invalid" $entries)) -}}
  {{- fail "readinessGates.allowedResources must be a list" -}}
{{- end -}}
{{- $label := "[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?" -}}
{{- $apiVersionPattern := printf "^%s(\\.%s)*/[a-z]([-a-z0-9]{0,61}[a-z0-9])?$" $label $label -}}
{{- $labelPattern := printf "^%s$" $label -}}
{{- $seen := dict -}}
{{- $targets := list -}}
{{- range $index, $entry := $entries -}}
  {{- $path := printf "readinessGates.allowedResources[%d]" $index -}}
  {{- if not (kindIs "map" $entry) -}}
    {{- fail (printf "%s must be a map" $path) -}}
  {{- end -}}
  {{- if not (and (kindIs "string" $entry.apiVersion) (regexMatch $apiVersionPattern $entry.apiVersion)) -}}
    {{- fail (printf "%s.apiVersion must be a non-core group/version" $path) -}}
  {{- end -}}
  {{- $group := first (splitList "/" $entry.apiVersion) -}}
  {{- if or (gt (len $group) 253) (eq $group "rbac.authorization.k8s.io") -}}
    {{- fail (printf "%s.apiVersion group is invalid or disallowed" $path) -}}
  {{- end -}}
  {{- if not (and (kindIs "string" $entry.kind) (regexMatch "^[A-Z][A-Za-z0-9]{0,62}$" $entry.kind)) -}}
    {{- fail (printf "%s.kind must be an exact Kubernetes kind" $path) -}}
  {{- end -}}
  {{- if not (and (kindIs "string" $entry.resource) (regexMatch $labelPattern $entry.resource)) -}}
    {{- fail (printf "%s.resource must be an exact resource without subresources" $path) -}}
  {{- end -}}
  {{- if not (and (kindIs "slice" $entry.namespaces) (gt (len $entry.namespaces) 0)) -}}
    {{- fail (printf "%s.namespaces must be a nonempty list" $path) -}}
  {{- end -}}
  {{- range $namespace := $entry.namespaces -}}
    {{- if not (and (kindIs "string" $namespace) (regexMatch $labelPattern $namespace)) -}}
      {{- fail (printf "%s.namespaces must contain exact Kubernetes namespace names" $path) -}}
    {{- end -}}
    {{- $key := printf "%s,%s,%s" $entry.apiVersion $entry.kind $namespace -}}
    {{- if hasKey $seen $key -}}
      {{- if ne (get $seen $key) $entry.resource -}}
        {{- fail (printf "%s.resource conflicts with another allowlist entry" $path) -}}
      {{- end -}}
    {{- else -}}
      {{- $_ := set $seen $key $entry.resource -}}
      {{- $targets = append $targets (dict "apiVersion" $entry.apiVersion "group" $group "kind" $entry.kind "resource" $entry.resource "namespace" $namespace) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- toJson $targets -}}
{{- end -}}
