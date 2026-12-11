{{/*
The Registry Server's config.yaml, as the ConfigMap ships it: `config`, with
the database connection filled from `global.postgres` when
`config.database.host` is empty. `configHash` hashes this output, so a change
that arrives through a global rolls the pods.
*/}}
{{- define "toolhive-registry-server.renderedConfig" -}}
{{- $cfg := .Values.config | deepCopy -}}
{{- $gp := dict -}}
{{- if .Values.global -}}
{{-   $gp = .Values.global.postgres | default dict -}}
{{- end -}}
{{- if and (not $cfg.database.host) $gp.host -}}
{{-   $_ := set $cfg.database "host" $gp.host -}}
{{-   $_ := set $cfg.database "port" ($gp.port | default 5432) -}}
{{-   if $gp.sslMode -}}
{{-     $_ := set $cfg.database "sslMode" $gp.sslMode -}}
{{-   end -}}
{{- end -}}
{{- $cfg | toYaml -}}
{{- end -}}
