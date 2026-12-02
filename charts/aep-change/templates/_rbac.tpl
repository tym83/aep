{{- /* Rights of one component ("api" or "controller") in an organization namespace. */ -}}
{{- define "aep-change.orgRules" -}}
{{- if eq . "api" }}
- apiGroups: [aep.aenix.io]
  resources: [changerequests]
  verbs: [get, list, create, delete]
{{- end }}
- apiGroups: [aep.aenix.io]
  resources: [changerequests/status]
  verbs: [get, update, patch]
{{- if eq . "controller" }}
- apiGroups: [aep.aenix.io]
  resources: [externalclusters]
  verbs: [get, list, create, delete]
- apiGroups: [coordination.k8s.io]
  resources: [leases]
  verbs: [get, create, update, delete]
{{- end }}
{{- end -}}
