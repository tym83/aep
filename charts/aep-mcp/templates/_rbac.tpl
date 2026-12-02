{{- /* Read-only rights of the MCP ServiceAccount in a tier namespace. */ -}}
{{- define "aep-mcp.tenantRules" -}}
- apiGroups: [""]
  resources: [events, resourcequotas, persistentvolumeclaims]
  verbs: [get, list]
{{- range $group, $resources := dict "ai.aenix.io" (list "models" "usagepolicies") "apps.cozystack.io" (list "postgreses" "redises" "kuberneteses" "kubernetesnodeses" "kafkas" "rabbitmqs" "mysqls" "clickhouses") "helm.toolkit.fluxcd.io" (list "helmreleases") "postgresql.cnpg.io" (list "clusters") "kamaji.clastix.io" (list "tenantcontrolplanes") "kubevirt.io" (list "virtualmachineinstances") "backups.cozystack.io" (list "backups") }}
{{- $enabled := list }}
{{- range $resources }}
{{- if index $.Values.rbac.kinds . }}{{ $enabled = append $enabled . }}{{ end }}
{{- end }}
{{- if $enabled }}
- apiGroups: [{{ $group | quote }}]
  resources: {{ toJson $enabled }}
  verbs: [get, list]
{{- end }}
{{- end }}
{{- end -}}
