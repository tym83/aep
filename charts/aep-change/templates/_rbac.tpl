{{- /* Rights of one component ("api", "controller" or "gitops") in an organization namespace. */ -}}
{{- define "aep-change.orgRules" -}}
{{- if eq . "gitops" }}
- apiGroups: [aep.aenix.io]
  resources: [changerequests]
  verbs: [get, list, create]
- apiGroups: [aep.aenix.io]
  resources: [changerequests/status]
  verbs: [get, update]
# The organization repository's read credential and webhook secret, written
# by the operator, and the optional commit status token.
- apiGroups: [""]
  resources: [secrets]
  resourceNames: [aep-gitops-vcs, aep-gitops-webhook, aep-gitops-feedback]
  verbs: [get]
{{- else }}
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
{{- end }}
{{- end -}}
