{{- define "lw.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "lw.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "lw.selector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "lw.config" -}}
{{- $cfg := deepCopy .Values.config -}}
{{- $_ := set $cfg "data_dir" "/data" -}}
{{- $server := default dict (get $cfg "server") -}}
{{- $_ := set $server "listen" (printf ":%v" .Values.service.port) -}}
{{- $_ := set $cfg "server" $server -}}
{{- if .Values.admin.enabled -}}
{{- $_ := set $cfg "admin" (dict "listen" (printf ":%v" .Values.admin.port)) -}}
{{- else -}}
{{- $_ := set $cfg "admin" (dict "listen" "") -}}
{{- end -}}
{{- if not (dig "log" "format" "" $cfg) -}}
{{- $_ := set $cfg "log" (merge (default dict (get $cfg "log")) (dict "format" "json")) -}}
{{- end -}}
{{- toPrettyJson $cfg -}}
{{- end -}}
