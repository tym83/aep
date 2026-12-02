{{- /*
Component access settings as JSON. Missing keys (helm upgrade --reuse-values
from an older release) take the defaults; an explicitly empty release disables
that component's grants.
*/ -}}
{{- define "aep.componentAccess" -}}
{{- $ca := .Values.componentAccess | default dict -}}
{{- $change := $ca.change | default dict -}}
{{- $mcp := $ca.mcp | default dict -}}
{{- $out := dict "changeRelease" "aep-change" "changeNamespace" "aep-system" "changeSecretNameTemplate" "aep-change-{org}" "changeGitOps" false "changeGitOpsWebhookURL" "" "mcpRelease" "cozystack-mcp" "mcpNamespace" "aep-system" -}}
{{- if hasKey $change "release" }}{{ $_ := set $out "changeRelease" ($change.release | default "") }}{{ end -}}
{{- with $change.serviceAccountNamespace }}{{ $_ := set $out "changeNamespace" . }}{{ end -}}
{{- with $change.secretNameTemplate }}{{ $_ := set $out "changeSecretNameTemplate" . }}{{ end -}}
{{- if $change.gitops }}{{ $_ := set $out "changeGitOps" true }}{{ end -}}
{{- with $change.gitopsWebhookURL }}{{ $_ := set $out "changeGitOpsWebhookURL" . }}{{ end -}}
{{- if hasKey $mcp "release" }}{{ $_ := set $out "mcpRelease" ($mcp.release | default "") }}{{ end -}}
{{- with $mcp.serviceAccountNamespace }}{{ $_ := set $out "mcpNamespace" . }}{{ end -}}
{{- toJson $out -}}
{{- end -}}
