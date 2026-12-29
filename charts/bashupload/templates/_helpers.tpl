{{/*
Expand the name of the chart.
*/}}
{{- define "bashupload.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "bashupload.fullname" -}}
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
Create chart name and version as used by the chart label.
*/}}
{{- define "bashupload.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "bashupload.labels" -}}
helm.sh/chart: {{ include "bashupload.chart" . }}
{{ include "bashupload.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "bashupload.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bashupload.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app: bashupload
{{- end }}

{{/*
Namespace name
*/}}
{{- define "bashupload.namespace" -}}
{{- default .Values.namespace.name .Release.Namespace }}
{{- end }}

{{- define "bashupload.statsEnabled" -}}
{{- if eq .Values.stats.enabled nil -}}
{{- not (empty (trim (toString .Values.redis.url))) -}}
{{- else -}}
{{- .Values.stats.enabled -}}
{{- end -}}
{{- end -}}

{{/* Require Redis for statistics, resumable sessions and deduplication. */}}
{{- define "bashupload.validateRedis" -}}
{{- if or (eq (include "bashupload.statsEnabled" .) "true") .Values.dedup.enabled .Values.resumable.enabled }}
{{- if empty (trim (toString .Values.redis.url)) }}
{{- fail "redis.url is required when stats.enabled=true, dedup.enabled=true or resumable.enabled=true" }}
{{- end }}
{{- if not (regexMatch "^rediss?://" (trim (toString .Values.redis.url))) }}
{{- fail "redis.url must start with redis:// or rediss:// when stats.enabled=true, dedup.enabled=true or resumable.enabled=true" }}
{{- end }}
{{- end }}
{{- if .Values.dedup.enabled }}
{{- if lt (len (toString .Values.dedup.secret)) 32 }}
{{- fail "dedup.secret must contain at least 32 bytes when dedup.enabled=true or resumable.enabled=true" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Normalize a Redis key prefix the way the application does: trim spaces, drop one
trailing colon, and fall back to the built-in default when nothing is left.
*/}}
{{- define "bashupload.normalizeRedisPrefix" -}}
{{- $prefix := trimSuffix ":" (trim (toString .prefix)) -}}
{{- if eq $prefix "" -}}
{{- .fallback -}}
{{- else -}}
{{- $prefix -}}
{{- end -}}
{{- end }}

{{/* The application may spend 30s finishing in-flight requests, 15s waiting for
     stragglers, and 30s draining statistics before it exits, so a shorter grace
     period lets SIGKILL truncate shutdown. */}}
{{- define "bashupload.validateGracePeriod" -}}
{{- if lt (int (toString .Values.terminationGracePeriodSeconds)) 75 }}
{{- fail "terminationGracePeriodSeconds must be at least 75 to cover the 75s shutdown budget" }}
{{- end }}
{{- end }}

{{/* The application rejects equal Redis prefixes whenever REDIS_URL
     is set, so the chart must reject them in the same cases. Prefixes are
     normalized first, because the application substitutes defaults for empty
     values and would otherwise compare pairs the chart never sees. */}}
{{- define "bashupload.validateRedisPrefixes" -}}
{{- if not (empty (trim (toString .Values.redis.url))) }}
{{- $stats := include "bashupload.normalizeRedisPrefix" (dict "prefix" .Values.stats.redisPrefix "fallback" "bashupload:stats") }}
{{- $dedup := include "bashupload.normalizeRedisPrefix" (dict "prefix" .Values.dedup.redisPrefix "fallback" "bashupload:dedup") }}
{{- if .Values.resumable.enabled }}
{{- $resume := include "bashupload.normalizeRedisPrefix" (dict "prefix" .Values.resumable.redisPrefix "fallback" "bashupload:resumable") | printf "%s:" }}
{{- range $prefix := list (printf "%s:" $stats) (printf "%s:" $dedup) }}
{{- if or (hasPrefix $resume $prefix) (hasPrefix $prefix $resume) }}
{{- fail "resumable.redisPrefix must not overlap stats.redisPrefix or dedup.redisPrefix" }}
{{- end }}
{{- end }}
{{- end }}
{{- if eq $stats $dedup }}
{{- fail "stats.redisPrefix and dedup.redisPrefix must be different" }}
{{- end }}
{{- end }}
{{- end }}
