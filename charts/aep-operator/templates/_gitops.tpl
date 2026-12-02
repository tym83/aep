{{- /* Usernames of fleet.gitops.serviceAccounts as a JSON list. */ -}}
{{- define "aep.gitopsIdentities" -}}
{{- $ids := list -}}
{{- range ((.Values.fleet | default dict).gitops | default dict).serviceAccounts -}}
{{- $ids = append $ids (printf "system:serviceaccount:%s:%s" (required "fleet.gitops.serviceAccounts[].namespace required" .namespace) (required "fleet.gitops.serviceAccounts[].name required" .name)) -}}
{{- end -}}
{{- toJson $ids -}}
{{- end -}}
