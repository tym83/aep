# Known gaps

- **Bootstrap authorization cleanup is eventual.** The operator prunes chart-managed
  broad cluster bindings on Organization reconciliation and reports
  `ControlPlaneHardened` on every Organization. Helm upgrades can recreate those
  bindings until the next reconciliation. On a legacy aep-cp no Organizations
  means no cleanup; a managed ControlPlane hardens itself (`Hardened`) also
  without Organizations, and they report its result. Unlabelled,
  foreign-managed and AEP-labelled offenders require manual review.
  Report-only mode never deletes. Verify the condition after upgrades. See
  [operator hardening and flags](operator.md#installation).

- **Admin kubeconfig withholding is an upstream dependency.** Cozystack must expose
  `withholdAdminKubeconfig` to trusted organization provisioning. The operator
  uses super-admin only for the app-cluster bootstrap and contract upgrades, then scoped SA
  tokens. Flux remote HelmReleases still use `super-admin.svc` as required by the
  current Cozystack delivery contract; hiding it from tenant users remains pending.
- **User access needs API servers that trust the AEP realm.** The operator binds
  the `aep-<org>-<role>` groups in tenant namespaces and tier clusters and maps
  brokered OIDC/SAML groups into them, but it does not configure OIDC on the
  management or tier kube-apiservers; a tier cluster in Cozystack `System` OIDC
  mode trusts only the platform realm. LDAP user federation and social providers
  have no group mapper; their membership stays manual. See
  [organization user access](operator.md#organization-user-access).
- **Two per-organization settings still live in chart values.** The operator
  grants the change service and the MCP their organization access from
  Organization objects (see [component access](operator.md#component-access)),
  but the `aep-mcp` NetworkPolicy admits SRE agents only from the `aep-<org>`
  namespaces in its `organizations` list, and the ITSM bridge is one Helm
  release per organization whose Roles in `tenant-<org>` and
  `tenant-<org>-<tier>` come from that release's values. The
  [platform repository](gitops.md) keeps both in Git next to the
  Organization, and Flux drift detection restores the bridge Roles after an
  organization is recreated; with releases installed by hand, the ITSM bridge
  release must be upgraded to restore them.
- **Git-driven operation leaves a few steps outside Git.** The platform
  repository needs its Git credentials and SOPS key created by hand, the fleet
  chart PVC is staged and each external cluster is joined with `aep-fleet join`
  outside Flux, and Organizations and ControlPlanes are deleted explicitly
  rather than pruned. A Git-driven cluster assignment records no approval in
  the cluster: its separation of duties is the repository's branch protection
  and CODEOWNERS, which AEP cannot verify. See
  [what stays manual](gitops.md#what-stays-manual).
- **The organization repository applies non-production only.** Flux applies
  `spec.gitops` as an identity confined to developer kinds and non-production
  bindings; production entries in `production/` become change requests
  through merge requests instead (see the next item). Removing a Project,
  Component or Resource from the repository fails the Kustomization, because
  cascading deletion is reserved for an operator-reviewed decommission. The
  Kustomization uses the control plane's `super-admin.svc` kubeconfig and
  impersonates the identity, like the remote HelmReleases. See
  [organization repository](gitops.md#organization-repository).
- **Production merge requests have limits.** The GitOps source of the change
  service trusts the merge request review only as far as the VCS reports it:
  GitLab reports no commit per approval, so an approval counts when it was
  given after GitLab recorded the version that introduced the merged head, or
  at any time when the merge request never had another head; GitHub reviews
  count on the merged head commit. GitLab records a version about a second
  after a push, so an approval given within that second after a later push
  must be repeated, and a push within that second of opening the merge request
  cannot be told apart from the original head. Branch protection that requires approvals is still the
  repository's business; without enough eligible approvals the change waits
  in Pending. Git is not reconciled against production: a change made later
  through the portal stays until the next merge request changes that entry,
  and removing an entry does nothing (use `state: Absent`). A new production
  resource binding is created by a promote, so its parameters apply with the
  next merge request that changes the entry. The Keycloak client of the
  source (`aep-change-gitops`) and the optional commit status token
  (`aep-gitops-feedback`) are provisioned by hand, and only Keycloak is
  supported as the user directory. Merges older than the lookback (72 hours by
  default) are ignored. See [production](gitops.md#production).
- **Keycloak clients outside the organization set stay manual.** The operator
  manages `aep-<org>-argocd`, `aep-change-<org>` and `aep-<org>-publisher`
  (see [Keycloak clients](operator.md#keycloak-clients)) only in Keycloak;
  another IdP needs them by hand. The portal, CLI, GitLab, change GitOps
  source (`aep-change-gitops`), ITSM
  (`aep-itsm-<org>`) and SRE agent (`aep-<org>-sre-agent`) clients are still
  provisioned by an administrator. A `publisherClientIDTemplate` that renders a
  shared publisher ID needs that client by hand as well, and the publisher
  credential is written only to `aep-system/workload-publisher` of the nonprod
  cluster, so a renamed `storeSecrets.publisher` or a workflow plane outside the
  organization's clusters still needs a copy.
- **Kafka state is visible only through ServiceClaim status.** Strimzi runs in
  the tier application cluster, which the read API, portal and MCP evidence
  (management-cluster clients) cannot read; Kafka has no backup integration and
  external fleet clusters do not receive Strimzi.
- **Deletion requires a maintenance window.** Cross-cluster preflight cannot
  atomically freeze new Components/ServiceClaims. Stop writers before confirmation;
  an operator-reviewed decommission workflow is still needed. User cascading
  deletion is blocked by admission until that workflow exists.
- **Managed control plane limits.** Found while serving Organizations from a
  `ControlPlane` (not yet verified live):
  - External fleet clusters dial the single `--fleet-gateway-url` of the
    operator, not the gateway of their Organization's ControlPlane, and do not
    receive the CoreDNS entry for a fixed `spec.clusterGateway.host`: give that
    host a corporate DNS record and serve one control plane per fleet hub.
  - The fixed-host CoreDNS entry relies on the Cozystack coredns chart's
    `extraConfig` and its Corefile indentation (Cozystack v0.36 to v1.7
    inspected); a change there needs a corporate DNS record instead.
  - Build organizations are those with `spec.vcs`; the Organization API has no
    separate builds switch. `aep-builds` 0.3.0 takes one publisher client ID
    override for all organizations, so `publisherClientIDTemplate` must render
    its default or one shared ID.
  - Disabling content uninstalls it; a deselected ClusterResourceType is deleted
    even while Resources use it.
  - Whether Flux takes over content installed by hand with the Helm CLI under
    the same release names is unverified; adoption covers only
    ClusterResourceTypes.
  - `AuditReady` and backup readers (`spec.audit`, `spec.backup`) are not
    implemented.
  - The data plane secret backend is one Cozystack OpenBAO replica with file
    storage, served without TLS inside the management cluster (the Cozystack
    application disables it). Its single unseal key and root token live in a
    Secret in the operator namespace, so whoever reads that Secret controls
    every stored secret. People sign in with OIDC, and the root token is the
    break-glass credential.
  - OIDC sign-in to OpenBao needs Keycloak client management
    (`--keycloak-manage-clients`) and a management ingress controller of
    Cozystack's layout: `ingress-nginx` pods in the namespace named after the
    ingress class. OpenBao's own audit device is not configured.
  - A legacy aep-cp and external fleet clusters get no `default`
    ClusterSecretStore.
