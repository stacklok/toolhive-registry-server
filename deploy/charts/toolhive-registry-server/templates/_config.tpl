{{/*
The Registry Server's config.yaml, as the ConfigMap ships it: `config`, with
the database connection filled from `global.postgres` when
`config.database.host` is empty, then `configOverrides` rendered with `tpl`
and deep-merged over it (maps merge key by key, a list replaces the list).
`configHash` hashes this output, so a change that arrives through a global or
an override rolls the pods.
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
{{- if not (or (kindIs "invalid" .Values.configOverrides) (kindIs "string" .Values.configOverrides)) -}}
{{-   fail (printf "configOverrides must be a template string, got %s" (kindOf .Values.configOverrides)) -}}
{{- end -}}
{{- with .Values.configOverrides -}}
{{- /* A tpl error quotes the template text, so the comment names the value. */ -}}
{{-   $overrides := tpl (print "{{/* configOverrides */}}" .) $ | fromYaml -}}
{{-   if hasKey $overrides "Error" -}}
{{-     fail (printf "configOverrides must render a YAML map: %s" $overrides.Error) -}}
{{-   end -}}
{{-   $cfg = mergeOverwrite $cfg $overrides -}}
{{- end -}}
{{- $cfg | toYaml -}}
{{- end -}}
