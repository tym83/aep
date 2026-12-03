# Organization operator (stage 1)

The operator runs on the Cozystack management cluster. It provisions dedicated
application clusters and registers them with an OpenChoreo 1.4.0-m.3 control
plane (aep-cp). The supported path is an operator-managed aep-cp: a
[ControlPlane resource](#controlplane-resource) installs and manages it, and
Organizations use it by reference or as the default. An existing, hand-built
aep-cp can still be used through the legacy `--aepcp-*` flags. Organizations
never install aep-cp or change its Helm release.

## Installation

Build the operator image with `docker build -f Dockerfile.operator -t <image> .`
and the bridge image with the repository's default Dockerfile. Publish images to
your own registry before deployment; the chart's image names are placeholders.

With an operator-managed control plane (supported), install the operator with
a default ControlPlane name, then create that ControlPlane (see
[ControlPlane resource](#controlplane-resource) and [install.md](install.md)):

```sh
helm upgrade --install aep-operator charts/aep-operator \
  --namespace aep-system --create-namespace \
  --set image=<operator-image> --set bridgeImage=<bridge-image> \
  --set controlPlane.default=default
```

With an existing aep-cp (legacy), point the operator at it instead:

```sh
helm upgrade --install aep-operator charts/aep-operator \
  --namespace aep-system --create-namespace \
  --set image=<operator-image> --set bridgeImage=<bridge-image> \
  --set aepcpKubeconfigSecret=tenant-aep-cp/kubernetes-aepcp-admin-kubeconfig \
  --set aepcpTenantNamespace=tenant-aep-cp --set aepcpCluster=aepcp
```

Cozystack's aggregated Tenant/Kubernetes/KubernetesNodes APIs, Kamaji, Flux OCI
sources and Helm controllers, and Cilium CCNP must already be installed.
Organization repositories (`spec.gitops`) also need Flux's Git source and
kustomize-controller; the chart grants the operator GitRepositories and
Kustomizations for them. The
operator namespace must exist. On a managed control plane the operator creates
its own scoped identity. For a legacy aep-cp, supply credentials with permission
to manage organization namespaces, OpenChoreo objects and admission policies,
read gateway Deployments/Secrets, and create SelfSubjectReviews. Its Kubernetes
identity must be dedicated to the operator, distinct from OpenChoreo's API
identity and users.

The operator checks installation-wide `ClusterAuthzRoleBindings` before tenant
provisioning on every Organization reconciliation, including startup reconciliation.
`ControlPlaneHardened` reports False with the sorted names of remaining bindings
for any `groups` claim, `client_id=service_mcp_client`, or the shared
`workload-publisher-binding`. Failed inspection also reports False. Ready requires
this condition to be True. Invalid Organizations still poll every minute; pending
ones retry with their normal provisioning cadence/backoff. On a legacy aep-cp at
least one Organization must exist for this reconciliation-based installation
check to run. A managed ControlPlane runs the check itself (`Hardened`), also
without Organizations, and its Organizations report that result as
`ControlPlaneHardened` instead of inspecting the installation again.

By default it deletes matching objects only when `app.kubernetes.io/managed-by=Helm`
and either `app.kubernetes.io/instance=openchoreo-control-plane` or
`release=openchoreo-control-plane` are present. Any `aep.aenix.io/*` label protects
an object from deletion. Unmanaged offenders remain visible for manual review.
Allow-listed client IDs are exempt (only for a `client_id` claim).
Each successful deletion emits a `BootstrapBindingPruned` Event on the triggering
Organization. The control-plane credentials need list/delete permission on
`clusterauthzrolebindings`. Helm upgrades may recreate bootstrap bindings; the
operator removes them again on reconciliation. This is eventual cleanup, so verify
`ControlPlaneHardened=True` before onboarding users and after upgrades.
With `--prune-bootstrap-bindings=false`, the operator only reports this condition.
The chart exposes `pruneBootstrapBindings` and `bootstrapBindingSystemClients`
values for these flags.

Each organization receives an owned `aep-workload-publisher` AuthzRoleBinding in
its namespace, mapping `client_id=aep-<org>-publisher` to the existing
`ClusterAuthzRole/workload-publisher`. With the Keycloak integration the operator
creates that client for build organizations; see
[Keycloak clients](#keycloak-clients).

The change controller acts in protected environments through its own identity.
The operator creates `AuthzRole/aep-change-executor` (read access plus create,
update and delete of release bindings in every environment of the organization)
and binds it to `client_id=aep-change-<org>`, the change service's default
client ID template. With the Keycloak integration the operator creates this
client and its `aep-change-<org>` Secret (see [Keycloak clients](#keycloak-clients));
otherwise provision both by hand. No user group receives these rights in
protected environments.

Configure Keycloak as OIDC IdP
and emit the `groups` claim without a Kubernetes audience in portal tokens.
The isolated stand realm was `aepdev`; this operator never assumes `cozy`.

## Organization contract

```yaml
apiVersion: aep.aenix.io/v1alpha1
kind: Organization
metadata:
  name: acme
spec:
  displayName: ACME Payments
  profile: standard
  costCenter: CC-4711
  quotas: {cpu: "64", memory: 128Gi, storage: 2Ti, gpu: "0"}
  environments:
    - {name: dev, tier: nonprod, changeModel: none}
    - {name: stage, tier: nonprod, changeModel: none}
    - {name: prod, tier: prod, changeModel: required}
  tiers:
    nonprod:
      cluster:
        version: v1.35
        nodeGroups:
          md0: {minReplicas: 2, maxReplicas: 3, instanceType: u1.large}
      services: {allowedKinds: [Postgres, Redis, Kafka], maxPreset: u1.large}
    prod:
      cluster:
        version: v1.35
        nodeGroups:
          md0: {minReplicas: 3, maxReplicas: 4, instanceType: u1.large}
      services: {allowedKinds: [Postgres, Redis], maxPreset: u1.large}
  access:
    developer: [AD-ACME-Dev]
    platform: [AD-ACME-Platform]
    approver: [AD-ACME-CAB]
    admin: [AD-ACME-Admins]
    auditor: [AD-ACME-Audit]
```

Names are lowercase alphanumeric, up to 32 characters; `aep`, `root`, `cozy`,
`system` are reserved. Ownership uses the Organization **UID**, not its name.
Existing objects without matching ownership are never adopted, including the
manually created stand tenants. Profile changes require an explicit migration.
`small` creates only the nonprod physical tier, shared by logical nonprod/prod environments;
`regulated` reports `InvalidSpec` / not implemented. Only `md0` is supported.

`quotas` means the **total user budget**. Standard divides it equally across two
tiers, with indivisible remainders in nonprod; small assigns it to one tier.
Each tier receives another 20 CPU limit and 8Gi memory for its control plane.
The parent receives the sum, including overhead. Cozystack converts CPU limit to
requests at 10:1: user CPU 16 becomes tier CPU 36, giving 3.6 CPU requests.
Storage/GPU are split without overhead. Cost center and display name are metadata
for future accounting integrations, not billing implementation.

## Reconciliation

1. Create the parent Tenant in `tenant-root`, wait for observed Ready, then create
   and wait for each child sequentially. Gateway, ingress, etcd, monitoring and
   seaweedfs are disabled; host is empty. Install the root etcd/ingress workaround
   **before** waiting for clusters, because etcd connectivity is a prerequisite.
   Once the tenants are Ready, grant the AEP components (change service, MCP)
   access to the tenant namespaces, reported by `ComponentAccessReady`; see
   [component access](#component-access).
2. Create `Kubernetes/apps` and `KubernetesNodes/apps-md0` in each tier namespace,
   using replicated storage, cert-manager and Gateway API addons. Check Kamaji's
   version status, current addon HelmRelease conditions, and at least md0's minimum
   Ready nodes. Application Ready alone is insufficient. After ten minutes with a
   Ready control plane, zero nodes and no bootstrap token, force the base release.
   Also retry addons reporting `context deadline exceeded`. Record Events and a
   bounded remediation history; throttle each release to one remediation/10 min.
3. Find exactly one mirrored `cluster-gateway-external` Service in the configured
   aep-cp tenant. Verify its VM selector and render the egress/ingress pair using
   TCP 8443's numeric targetPort. Reconcile it again on each poll, including port
   changes. Verify the hostname against the gateway Deployment's mounted server
   certificate. If missing, report the exact name to add to
   `clusterGateway.tls.dnsNames`; reconcile the aep-cp chart and restart its gateway.
4. Bootstrap a tier-local `aep-system/aep-operator` SA, scoped RBAC, the embedded
   ServiceClaim CRD, bridge RBAC/admission and agent ClusterRole. Only bootstrap
   uses `super-admin.svc`. Subsequent operations and token renewals use the SA.
   The credential Secret records the contract revision; when an upgraded
   operator ships a different contract, it reinstalls it once with
   `super-admin.svc`.
   Its ClusterRole only lists Nodes and ServiceClaims, manages ClusterSecretStores
   and reads the service account issuer discovery documents; namespace Roles handle
   data-plane Secrets/ConfigMaps, listing kube-system bootstrap tokens, issuing
   tokens for the two named SAs and the secret store ServiceAccount in
   `external-secrets`. Credentials remain on management in owned Secrets.
5. Generate one ECDSA P-256 CA per tier, valid three years, and keep it only
   in `aep-system/agent-ca-<org>-<tier>` on management; see
   [agent certificates](#agent-certificates-and-ca-rotation). The tier receives
   the CA **certificates** in `openchoreo-data-plane/aep-agent-ca` (`ca.crt`).
   Copy the aep-cp gateway CA **certificate**
   into `cluster-gateway-ca` ConfigMap. Install OCI sources and remote HelmReleases
   for kgateway-crds/ kgateway v2.3.11 and openchoreo-data-plane 1.4.0-m.3 (into
   `openchoreo-data-plane`) and strimzi-kafka-operator 0.50.0 (into `aep-kafka`,
   with CRDs replaced on upgrade), with explicit dependencies, Cozystack sharding/target labels and the requested
   `super-admin.svc` kubeconfig reference. Agent certificates are signed by the
   operator with the tier CA; plane IDs are `<org>-<tier>`. Flux release readiness and actual DataPlane
   `status.agentConnection.connected` are both required.
6. Create the labeled organization namespace, namespaced DataPlanes, Environments
   and ordered default DeploymentPipeline on aep-cp. Its root must be nonprod.
   Do not create a Project. Generate five namespaced roles/bindings, including
   all four release-binding types with exact nonprod CEL restrictions. Platform
   object mutation is denied to each group. Install admission rules before granting
   access: delegated admin roles cannot expand the action allowlist or remove the
   nonprod constraints, reference ClusterAuthzRoles, or modify reserved `aep-*`
   roles. User access is granted only after `PoliciesReady`. Cascading Project/Component/Resource deletion currently requires platform
   decommission rather than permitting potentially destructive user deletion.
7. After `DataPlanesConnected`, deliver Kyverno and baseline/tier charts through
   remote Flux HelmReleases and wait for `PoliciesReady`. Production requires
   `spec.policy.cosignPublicKey`; its image verification always enforces. Independent
   policy maintenance expires exceptions every minute, executes approved
   `policy-exception` changes and collects compliance every five minutes. See
   [policies](policies.md) for configuration and publication.
   With `spec.compliance`, install trivy-operator per tier after the baseline
   bundle, run kube-bench Jobs on worker nodes and report
   `ComplianceScanningReady`, which does not block `Ready`. See
   [compliance](compliance.md).
8. Run a bridge Deployment per tier on management, using only a RoleBinding in
   that tier's namespace. Mount a token Secret as a directory (never subPath),
   request 24-hour bridge tokens and renew with 12 hours remaining. Honor the
   actual API-returned expiration. Set allowed kinds and maxPreset from the tier; propagate backupPolicy as a
   managed-application annotation for subsequent Backups Plan integration.
   Both tiers retain managed services. Credential renewal runs independently of
   provisioning gates while the Organization is active.
9. With `--keycloak-enabled`, create the `aep-<org>-<role>` groups in the
   existing configured realm, grant them their Cozystack tenant and tier cluster
   rights, and, with `--keycloak-idp-alias`, map the `spec.access` external groups
   into them. Every part is idempotent and reported by `AccessReady`. See
   [organization user access](#organization-user-access).
   With `--keycloak-manage-clients` (default on), also create the
   organization's Keycloak clients and write their credential Secrets,
   reported by `KeycloakClientsReady`; see [Keycloak clients](#keycloak-clients).
10. Install External Secrets Operator in every tier cluster and, on a managed
    control plane, the `default` ClusterSecretStore that OpenChoreo
    SecretReferences resolve through (`SecretStoreReady`, see
    [Data plane secret store](#data-plane-secret-store)).
11. With `spec.gitops`, deliver the organization repository: confine the
    GitOps identity on the control plane with admission policies and a Role,
    then create a Flux GitRepository and Kustomization on management that
    apply the repository to the organization namespace (`GitOpsReady`, see
    [organization repository](gitops.md#organization-repository)).
12. Bind every Project to the first environment of its DeploymentPipeline
    when that environment is nonprod (`ProjectBindingsReady`, see
    [project bindings](#project-bindings)).
13. With `spec.itsm`, run the organization's ITSM bridge: its namespace and a
    Flux HelmRelease of the `aep-itsm-bridge` chart (`ITSMBridgeReady`, see
    [ITSM bridge](#itsm-bridge)).
14. With `spec.alerting`, run the organization's alert notifier in `aep-<org>`:
    its ingest Secret and a Flux HelmRelease of the `aep-alert-notifier` chart
    (`AlertingReady`), and report delivery health from its read model
    (`AlertDeliveryHealthy`, see [on-call alert delivery](alerting.md)).

The conditions carry observedGeneration; errors return through the
controller workqueue's exponential backoff. Successful organizations poll every
minute for external drift and connection changes. Reconciliation never rolls back
completed resources. aep-cp objects are written through the operator's Kubernetes
client, not delegated user credentials. Cluster changes and source outages do not
justify transferring ownership to pre-existing objects.

## Project bindings

OpenChoreo creates a project's data plane namespace
(`dp-<org>-<project>-<env>-<hash>`) only for a ProjectReleaseBinding, and every
component ReleaseBinding in an environment without one fails with
`namespaces "dp-..." not found`. Components deploy themselves to the first
environment through `autoDeploy`, while a Project has no such field, so the
operator gives every Project its binding for the first environment: a new
project becomes usable in dev without manual steps, whether it came from the
portal, the OpenChoreo API or the organization repository.

On every Organization reconcile the operator lists the Projects and
ProjectReleaseBindings of the organization namespace on the control plane
and, for each Project:

- skips a Project that is being deleted; OpenChoreo deletes its bindings;
- finds the first environment of the Project's DeploymentPipeline, the source
  of a promotion path that no path targets, and does nothing unless
  `spec.environments` gives that environment the `nonprod` tier. Production
  bindings are written only by the change controller after an approved
  ChangeRequest;
- takes the release from `Project.status.latestRelease.name`, which
  OpenChoreo's Project controller sets whenever it cuts a new ProjectRelease,
  and waits until that ProjectRelease exists. The operator neither guesses the
  release from labels nor picks the newest by creation time, because the
  Project status is the controller's own record of its latest release;
- creates `ProjectReleaseBinding <project>-<env>` with `mode: Manage`, the
  project as owner, that release, and the labels `aep.aenix.io/organization:
  <organization UID>` and `aep.aenix.io/project-binding: first-environment`,
  when the project has no binding for that environment;
- moves `spec.projectRelease` of a binding to the new latest release only when
  the binding is the operator's own: it carries both labels, Flux does not
  apply it (no `kustomize.toolkit.fluxcd.io/name` label), and no field manager
  other than `aep-operator` has written its release.

Any other binding belongs to whoever wrote it, and the operator never adopts
it: a binding from the organization repository or `kubectl`, a binding of the
same project and environment under another name, or the operator's binding
after someone pinned another release with `occ project promote` or
`kubectl edit`. The operator then leaves the project alone, and promotion
from that binding is manual, as in plain OpenChoreo. The Organization's
minute resync picks up new Projects and releases; the operator keeps no
watch on the control plane. The operator identity on the control plane already
manages every `openchoreo.dev` resource, so the step needs no additional RBAC.

`ProjectBindingsReady` reports how many projects the operator bound, how many
have their own binding, how many wait for a release and how many stay unbound
because their first environment is production. A failure does not block the
other steps.

## Organization user access

The Keycloak integration (`--keycloak-enabled`) turns `spec.access` into working
access in three steps, all reported by `AccessReady`.

First, the operator creates the groups `aep-<org>-<role>` for the five roles,
`aep-<org>-finance` and, with Argo CD, `aep-<org>-<project>-developer` in the
configured realm.

Second, when `--keycloak-idp-alias` names an identity provider of the realm, the
operator maps every external group of `spec.access` into the AEP group of its
role with the standard Keycloak identity provider mapper: "Advanced Claim to
Group" (`oidc-advanced-group-idp-mapper`) for an OIDC broker and "Advanced
Attribute to Group" (`saml-advanced-group-idp-mapper`) for a SAML broker. Each
mapper matches the external group name exactly in the `--keycloak-idp-groups-claim`
claim or attribute, which may hold a list. Sync mode `FORCE` re-evaluates the
membership at every login, so removing a user from the external group also
revokes the AEP group. This works the same way for AD FS, Entra ID, Okta or any
other upstream that Keycloak brokers over OIDC or SAML, and it assumes nothing
about their group naming: `spec.access` holds the names exactly as the upstream
sends them (Entra ID sends object IDs unless configured to emit names). The
mappers are named `aep:<org>:<role>:<external group>`; the operator creates
missing ones, corrects changed ones, deletes those whose group left `spec.access`
and leaves every other mapper alone. Social providers and LDAP user federation
have no such mapper and are rejected with an `AccessReady` error; without the
flag group membership stays an administrator's task.

Third, the operator grants the AEP groups their rights from one table
(`UserGrants` in `internal/operator/useraccess.go`):

| AEP role | `tenant-<org>` | `tenant-<org>-nonprod` | `tenant-<org>-prod` | Tier clusters |
|---|---|---|---|---|
| developer | view | view | view | `view` |
| platform | admin | admin | admin | `cluster-admin` |
| approver | view | view | view | `view` |
| auditor | view | view | view | `view` |
| admin | admin | admin | admin | `cluster-admin` |

Developers get no Cozystack `use` level: they order services and deploy through
OpenChoreo, and `use` exposes tenant Secrets that include the application
cluster's admin kubeconfig. Tenant columns are Cozystack tenant access levels: the operator creates a
RoleBinding `aep:<role>:<level>` to `ClusterRole/cozy:tenant:<level>` in each
management namespace, the same roles the Cozystack tenant chart binds to its own
`tenant-<name>-<level>` groups. Nobody receives `super-admin`, which can create
tenants. A RoleBinding `aep:<org>:dashboard` in `cozy-public` binds all five
groups to `Role/cozy:tenant:dashboard`, as the tenant chart does, when that Role
exists. In tier clusters the bootstrap contract installs ClusterRoleBindings
`aep:user:<role>:<clusterrole>` with the super-admin credential; enabling or
disabling the integration changes the contract revision, so the operator
reinstalls it once. Only the admin level writes there, following the Cozystack
Kubernetes chart, whose `oidc.users` roles map `admin` to `cluster-admin` and
`view` to `view`; applications reach tier clusters through OpenChoreo and GitOps.

Each binding subject lists the group with and without a leading slash, because
Keycloak emits either depending on the groups mapper's full-path setting. The
bindings carry the organization owner label and `aep.aenix.io/user-access=true`;
the operator prunes owned bindings that leave the table and removes all of them
when the integration is disabled. They grant access only to tokens the API
server accepts: the management kube-apiserver must trust the realm that holds
the AEP groups and take groups from its `groups` claim without a prefix, and a
tier cluster needs OIDC configured for the same issuer (the operator does not
set `spec.oidc` on tier clusters). In `System` mode a Cozystack tier cluster
admits only tokens carrying the `tenant-<org>-<tier>-*` groups of the platform
realm, so it needs `CustomConfig` for an AEP realm. The management operator
needs `bind` on `cozy:tenant:view|use|admin` and `cozy:tenant:dashboard`; the
chart grants exactly these.

## Keycloak clients

With `--keycloak-enabled` and `--keycloak-manage-clients` (chart
`keycloak.manageClients`, default `true`), the operator also manages the
per-organization OIDC clients in the configured realm, so a new Organization
needs no client provisioning by hand. A client exists only while its feature is
on for the organization:

| Client | Created when | Settings | Credentials written to |
|---|---|---|---|
| `aep-<org>-argocd` | `spec.tiers.nonprod.argocd.enabled` | Confidential, authorization-code flow only, redirect URI `https://<Argo CD host>/auth/callback`, default client scope `groups` | Management Secret `<operator namespace>/argocd-<org>-oidc`, key `clientSecret` |
| `aep-change-<org>` | `--change-release` is set | Confidential, client-credentials grant only (service account), no other flows | Management Secret `tenant-<org>/<--change-secret-name-template>`, keys `client-id`, `client-secret`, `token-url` |
| `aep-<org>-publisher` | `spec.vcs` is set (the build organizations) | Same as `aep-change-<org>` | Secret `aep-system/workload-publisher` in the nonprod cluster, keys `client-id`, `client-secret`, read by the workflow plane's store as `storeSecrets.publisher` |
| `aep-itsm-<org>` | `spec.itsm` is set | Same as `aep-change-<org>`, plus default client scope `groups`, service account in realm group `aep-<org>-itsm` and, with `--itsm-aep-audience`, an audience mapper `aep-audience` | Management Secret `<bridge namespace>/aep-itsm-<org>-client`, keys `client-id`, `client-secret`, `token-url`, read by the bridge as `AEP_CLIENT_SECRET`; see [ITSM bridge](#itsm-bridge) |

The ControlPlane reconciler manages one more client per managed ControlPlane,
`aep-openbao-<name>`, owned through attribute `aep.aenix.io/control-plane`
instead of `aep.aenix.io/organization`. Its secret is written only into the
OpenBao OIDC configuration; see [Signing in to OpenBao](#signing-in-to-openbao).

The two OpenChoreo clients are created exactly as the stand provisions them:
the OpenChoreo API authorizes them only by the `client_id` claim of their
client-credentials tokens, which the operator binds in the
`aep-change-executor` and `aep-workload-publisher` AuthzRoleBindings, so they
need no roles, scopes or audience. Keycloak 26 or newer emits `client_id` in
service-account tokens.

Argo CD requests the `groups` scope, and Keycloak rejects scopes a client does
not have. The operator therefore assigns the realm client scope `groups` to the
Argo CD client, creating it with a group membership mapper (claim `groups`,
names without full path) when the realm has none. That scope is shared by the
realm and is never deleted. When an existing `groups` scope does not emit the
claim, the client receives its own group membership mapper.

Secrets are never regenerated. Keycloak generates a client's secret at
creation; on every reconciliation the operator reads it back and writes it to
the consumer's Secret, so rotating it in Keycloak propagates on the next pass.
Secrets carry the owner label and `aep.aenix.io/keycloak-client=<client ID>`;
keys the operator does not write, such as a `rootCA` added to the Argo CD
Secret, are kept. No secret value is logged or put in a condition.

Ownership is the client attribute `aep.aenix.io/organization=<org>`. An
existing client with the same client ID and no such attribute, such as one made
by hand before this release, is adopted: the operator sets the attribute and the
settings above but keeps its secret, other attributes and mappers. The same
applies to a hand-made consumer Secret without an owner label. A client whose
attribute names another organization is refused with a `KeycloakClientsReady`
error. When a feature is switched off, or the Organization is deleted, the
operator deletes the clients it owns and the owned credential Secrets; it never
deletes a client without its attribute.

`KeycloakClientsReady` does not block the other steps, but a failure keeps the
Organization `Pending`. With client management off the condition is True and
says so; clients and Secrets are then provisioned by hand as before.

The Keycloak account of `--keycloak-credentials-secret` signs in to the master
realm. Besides `manage-users` (groups) and `manage-identity-providers`
(federation mappers), client management needs `manage-clients` and
`view-clients` on the managed realm (roles of its `<realm>-realm` client in the
master realm, or of `realm-management` for an account of the realm itself).
`manage-clients` also covers creating the `groups` client scope.

## ITSM bridge

An Organization with `spec.itsm` gets its [ITSM bridge](itsm.md) from the
operator, so adding an organization needs no Helm release, Keycloak client or
client secret by hand:

```yaml
spec:
  itsm:
    adapter: servicenow            # servicenow, jira or webhook
    vendorUrl: https://acme.service-now.com
    credentialsSecret: itsm-acme   # in the bridge namespace, from the platform repository
    config:                        # adapter keys of the chart's config block
      tokenUrl: https://acme.service-now.com/oauth_token.do
      assignmentGroup: 0123456789abcdef0123456789abcdef
      mirrorSince: "2026-12-01T00:00:00Z"
    tiers: [nonprod, prod]         # default: every tier of the organization
```

`credentialsSecret` names a Secret in the bridge namespace that holds the
vendor credentials (`ITSM_CLIENT_SECRET` for ServiceNow, `ITSM_TOKEN` for Jira)
and the inbound HMAC keys (`ITSM_INBOUND_HMAC_SECRET`,
`ITSM_INBOUND_HMAC_KEY_ID`). The operator never writes it; the platform
repository provides it as a SOPS Secret or an ExternalSecret. `config` takes
any adapter key of the chart (`assignmentGroup`, `jiraProject`,
`jiraServiceDesk`, `jiraRequestType`, `jiraEmail`, `jiraDecisionStatuses`,
`jiraTransitions`, `mirrorSince`, `syncCmdb`, `services`, `standardTemplate`,
`companySysId`, `tokenUrl`, `clientId`). The keys the operator derives,
`organization`, `changeNamespace`, `aepUrl`, `aepTokenUrl`, `aepClientId`,
`confirmationUrl`, `adapter` and `vendorUrl`, are refused with
`ITSMBridgeReady` reason `InvalidSpec`, and nothing is installed.

For each such Organization the operator creates:

- the namespace `itsm-<org>` (`--itsm-namespace-template`, chart
  `itsm.namespaceTemplate`), unless it exists. A namespace it creates carries
  the owner label and `aep.aenix.io/itsm-bridge=true`; an existing one, such
  as a namespace the platform repository declares, is used as it is and never
  adopted;
- with `--keycloak-manage-clients`, the client `aep-itsm-<org>` and its Secret
  `aep-itsm-<org>-client` in that namespace (see
  [Keycloak clients](#keycloak-clients));
- with an authenticated registry mirror, the pull Secret `aep-mirror-pull`;
- the Flux HelmRelease `itsm` in that namespace, with `releaseName: itsm` and
  `storageNamespace` set to the namespace, drift detection enabled, three
  install and upgrade remediation retries and a 10-minute interval. It installs
  `itsm.chart.name` from `itsm.chart.sourceRef` (default HelmRepository
  `aep-gitops/aep`) at `itsm.chart.version`, which defaults to the operator
  chart's own version: release charts share one version.

The release values are derived. `config.organization` is the organization,
`config.changeNamespace` is `tenant-<org>`, `config.aepUrl` and
`config.confirmationUrl` come from `itsm.aepUrl` and `itsm.confirmationUrl`,
`config.aepTokenUrl` from `itsm.aepTokenUrl` or else the Keycloak realm's token
endpoint, `config.aepClientId` is `aep-itsm-<org>`, and `config.clientId` (the
vendor OAuth client) defaults to `aep-itsm-<org>` unless `spec.itsm.config`
sets it. `adapter`, `vendorUrl`, the other `config` keys, `credentialsSecret`
and `tiers` come from `spec.itsm`; `global.imageRegistry` and, with an
authenticated mirror, `global.imagePullSecrets` come from the operator's
registry settings. With client management the release sets `aepClientSecret`
to the operator's Secret, so the pod reads `AEP_CLIENT_SECRET` from it and
everything else from `credentialsSecret`; without it the pod reads
`AEP_CLIENT_SECRET` from `credentialsSecret` as before. Drift detection
restores the bridge Roles in `tenant-<org>` and `tenant-<org>-<tier>` when an
Organization and its tenants are recreated.

The change service authenticates the bridge like any caller: it verifies the
token against the realm issuer (and `oidc.audience`, when the `aep-change`
chart sets one) and lets members of any `aep-<org>-*` group read the
organization's changes and post notes. A `service-account-` user can never
record a decision, and its notes are recorded with `source: itsm`. The operator
therefore puts the client's service account into `aep-<org>-itsm`, which is
not an organization role: it grants no change creation, no tenant access and no
OpenChoreo rights. It gives the client the `groups` scope, so tokens carry the
claim, and, when `itsm.aepAudience` is set to the change service's
`oidc.audience`, an audience mapper.

The operator watches the HelmRelease and reports `ITSMBridgeReady`: True with
reason `NotConfigured` without `spec.itsm`, True with the HelmRelease message
when it is Ready, `Pending` while Flux installs or upgrades, and False with
reason `ReleaseFailed` and Flux's message when the release fails. Missing
operator values (`itsm.aepUrl`, `itsm.confirmationUrl`, a token endpoint) give
reason `NotConfigured`. Like `GitOpsReady`, the condition never holds the
Organization `Pending`.

Removing `spec.itsm`, or deleting the Organization, deletes the HelmRelease;
the operator waits until Flux has uninstalled the release, then deletes its
client Secret, its pull Secret and the namespace, the last only when the
operator created it. The Keycloak client goes with the other owned clients.
RBAC cannot limit namespace deletion by label, so the operator chart ships the
ValidatingAdmissionPolicy `aep-operator-namespace-deletion`, which lets the
operator delete only namespaces labelled `aep.aenix.io/itsm-bridge=true`.

A bridge installed by hand as release `itsm` in `itsm-<org>` is taken over in
place: the HelmRelease has the same release name and storage namespace, and
helm-controller upgrades a release it did not install instead of installing a
second one. The resources keep their names (`itsm-itsm`), the hand-made
client `aep-itsm-<org>` is adopted with its secret, and the hand-made
namespace stays. After the takeover `AEP_CLIENT_SECRET` may be removed from the
credentials Secret. Verify the takeover on a stand first, as for any Helm
release Flux adopts.

## Audit delivery

`spec.audit` sends the organization's audit stream to its SIEM and archive
destinations through the shared audit forwarder ([audit.md](audit.md)). The
operator validates the spec, checks that every referenced Secret exists in the
audit namespace (`--audit-namespace`, default `aep-system`), carries the label
`aep.aenix.io/audit-organization=<org>` and has the keys its destination type
needs, and writes ConfigMap `aep-audit-org-<org>` with the configuration
(Secret names only). It reads the forwarder's `aep-audit-status-<org>` and
reports three conditions, none of which blocks other steps or holds the
Organization:

| Condition | True when | Typical False reasons |
|---|---|---|
| `AuditDestinationsReady` | The forwarder applies the current generation and built every destination | `InvalidSpec`, `SecretNotFound`, `SecretNotBound`, `SecretIncomplete`, `DestinationInvalid`, `ConfigurationRefused`, `StatusUnknown`, `StatusStale` |
| `AuditSourcesReady` | Every selected source category has a source with a heartbeat in the last 15 minutes | `SourceNotRegistered`, `SourceStale`, `StatusStale` |
| `AuditDeliveryHealthy` | No destination is failing, none has an event older than five minutes, none dropped events in the last hour | `DeliveryFailing`, `DeliveryLagging`, `BacklogOverflow`, `Suspended`, `StatusStale` |

Without `spec.audit` all three are True with reason `NotConfigured` and the
configuration ConfigMap is removed. Status older than two minutes is unknown,
never healthy. Deleting the Organization removes the configuration; the
forwarder keeps the organization's queue on its volume.

The `spec.audit` schema generator is
`python3 tools/generate-organization-audit.py`.

## Component access

AEP components that run once per management cluster need rights in every
organization's namespaces. The operator derives these grants from the
Organization objects, so adding an Organization to Git is enough: no chart
lists organizations, and a recreated Organization gets its access back on the
next reconcile.

| Component | Namespace | Object | Grants |
|---|---|---|---|
| Change service (`aep-change` chart) | `tenant-<org>` | RoleBinding `aep:<ns>-<release>-org-api` to the chart's ClusterRole `<ns>-<release>-org-api`, subject ServiceAccount `<release>-api` | changerequests get/list/create/delete, changerequests/status get/update/patch |
| | `tenant-<org>` | RoleBinding `aep:<ns>-<release>-org-controller` to the chart's ClusterRole `<ns>-<release>-org-controller`, subject `<release>-controller` | changerequests/status get/update/patch, externalclusters get/list/create/delete, leases get/create/update/delete |
| | `tenant-<org>` | Role and RoleBinding `aep:<ns>-<release>-credentials`, subject `<release>-controller` | get on the Secret named by `--change-secret-name-template` |
| MCP (`aep-mcp` chart) | `tenant-<org>-<tier>` | RoleBinding `aep:<ns>-<release>-tenant` to the chart's ClusterRole `<ns>-<release>-tenant`, subject ServiceAccount `<release>` | get/list on the fixed evidence resources, see [AI](ai.md) |

The rights themselves live in ClusterRoles shipped by the component charts, so
the operator holds only `bind` on exactly these ClusterRole names (chart values
`componentAccess`), not the rights. The credential Role is per organization
because the Secret name differs; the operator holds Secret get itself. The
objects carry the organization owner label and
`aep.aenix.io/component-access=true`. Bindings are named after their role,
because a RoleBinding's roleRef is immutable: renaming a release creates new
bindings and prunes the old ones. An empty release (`--change-release=`,
`--mcp-release=`) removes that component's grants; deleting the Organization
removes all of them. They have other names than the deprecated static Roles of
the charts' `organizations` lists, which keep working alongside for one release.

`ComponentAccessReady` does not block the other steps, but a failure keeps the
Organization `Pending`. The usual cause is an operator chart whose
`componentAccess` values name a different release than the component chart, so
the API server refuses the binding (`bind` missing).

## Flags

| Flag | Default / meaning |
|---|---|
| `--mgmt-kubeconfig` | Empty: in-cluster credentials |
| `--namespace` | `aep-system`; chart uses its release namespace |
| `--aepcp-kubeconfig-secret` | Legacy aep-cp; required unless local file or `--default-control-plane`; management `namespace/name`, key `super-admin.svc` |
| `--aepcp-kubeconfig` | Local file; mutually exclusive with Secret reference |
| `--default-control-plane` | Empty; `ControlPlane` name for Organizations without `controlPlaneRef` (chart `controlPlane.default`) when no legacy kubeconfig is set; makes the legacy kubeconfig optional, see [Organizations on a ControlPlane](#organizations-on-a-controlplane) |
| `--aepcp-tenant-namespace` | Legacy aep-cp; `tenant-aep-cp` |
| `--aepcp-cluster` | Legacy aep-cp; `aepcp` |
| `--gateway-host-template` | `cluster-gateway.{{.DashedIP}}.nip.io`; also exposes `.ClusterIP`; used by legacy aep-cp and by ControlPlanes without `spec.clusterGateway.host` |
| `--tenant-egress-workaround` | `true`; false removes the owned workaround |
| `--bridge-image` | Required |
| `--prune-bootstrap-bindings` | `true`; false only reports unsafe installation bindings |
| `--bootstrap-binding-system-clients` | Comma-separated client IDs; defaults to `openchoreo-backstage-client,openchoreo-observer-resource-reader-client,openchoreo-rca-agent,openchoreo-finops-agent`; empty exempts none |
| `--change-release` | `aep-change`; release of the `aep-change` chart whose ServiceAccounts get organization access (chart `componentAccess.change.release`); empty grants none, see [component access](#component-access) |
| `--change-service-account-namespace` | `aep-system`; namespace of that release (chart `componentAccess.change.serviceAccountNamespace`) |
| `--change-secret-name-template` | `aep-change-{org}`; must match the change chart's `openchoreo.secretNameTemplate` (chart `componentAccess.change.secretNameTemplate`) |
| `--mcp-release` | `cozystack-mcp`; release of the `aep-mcp` chart whose ServiceAccount reads tier namespaces (chart `componentAccess.mcp.release`); empty grants none |
| `--mcp-service-account-namespace` | `aep-system`; namespace of that release (chart `componentAccess.mcp.serviceAccountNamespace`) |
| `--keycloak-enabled` | `false` |
| `--keycloak-url` | Required when enabled; trusted HTTPS endpoint |
| `--keycloak-realm` | Required when enabled; existing isolated realm |
| `--keycloak-credentials-secret` | Required when enabled; management `namespace/name`, keys `username`, `password` |
| `--keycloak-idp-alias` | Empty: no federation mapping. Alias of the realm's OIDC (`oidc`, `keycloak-oidc`) or SAML identity provider whose external groups `spec.access` lists; requires `--keycloak-enabled` |
| `--keycloak-idp-groups-claim` | `groups`; the provider's claim (OIDC) or attribute (SAML) carrying external group names |
| `--keycloak-manage-clients` | `true`; with `--keycloak-enabled`, manage the per-organization Keycloak clients and their credential Secrets (chart `keycloak.manageClients`), see [Keycloak clients](#keycloak-clients) |
| `--audit-namespace` | `aep-system`; namespace of the shared audit forwarder: organization audit configurations, destination Secrets and status (chart `audit.namespace`), see [Audit delivery](#audit-delivery) |
| `--audit-ca-secret` | `aep-audit-tls`; the forwarder serving certificate Secret in the audit namespace whose `ca.crt` ControlPlane API servers trust (chart `audit.caSecret`) |
| `--itsm-namespace-template` | `itsm-{org}`; bridge namespace of an Organization with `spec.itsm`; must contain `{org}` (chart `itsm.namespaceTemplate`), see [ITSM bridge](#itsm-bridge) |
| `--itsm-chart-name` | `aep-itsm-bridge` (chart `itsm.chart.name`) |
| `--itsm-chart-source` | `kind/namespace/name` of the Flux chart source (chart `itsm.chart.sourceRef`, default `HelmRepository/aep-gitops/aep`) |
| `--itsm-chart-version` | Release builds: the build version without `v`; the chart passes `itsm.chart.version` or its own version; empty follows the newest chart |
| `--itsm-aep-url` | Change service URL the bridges call (chart `itsm.aepUrl`); required for `spec.itsm` |
| `--itsm-aep-token-url` | Token endpoint of the bridge clients (chart `itsm.aepTokenUrl`); empty uses the Keycloak realm's |
| `--itsm-confirmation-url` | Approval UI base URL (chart `itsm.confirmationUrl`); required for `spec.itsm` |
| `--itsm-aep-audience` | Empty; the change service's `oidc.audience`, added to `aep-itsm-<org>` tokens (chart `itsm.aepAudience`) |

Local execution still needs routes to the internal tier API Service addresses;
`super-admin.svc` does not work from an ordinary laptop without network access.
Use explicit local aep-cp kubeconfig/port-forward if needed. The management operator
is the supported continuous mode. Do not persist port-forward endpoints in tier
credentials used by bridge pods.

## ControlPlane resource

`ControlPlane.aep.aenix.io/v1alpha1` (cluster-scoped, short name `aepcp`)
declares an operator-managed aep-cp: Cozystack tenant and cluster, `domain`
(`console.<domain>`, `api.<domain>`), ingress with exactly one of
`clusterIssuer` or `tlsSecretRef`, OIDC, portal, cluster gateway host, content,
audit, backup and adoption. The CRD defaults the tenant (`tenant-root`/`aepcp`, namespace `tenant-aepcp`;
tenant names are alphanumeric because Cozystack joins them with dashes),
cluster (`aepcp`, `v1.35`, `replicated`, 3–4 × `u1.large`, 20Gi) and portal
database, and keeps the tenant and cluster names immutable. An invalid spec is
`Rejected` (`Ready=False`, reason `InvalidSpec`).

The operator installs a valid ControlPlane in this order, one condition per
step; a step waits for the previous ones:

| Condition | What the operator does |
|---|---|
| `TenantReady` | Tenant `spec.tenant.name` in `spec.tenant.parent`, all tenant services off, `spec.tenant.quotas` |
| `NetworkPathsReady` | With `--tenant-egress-workaround`, CCNP `aep-cp-<name>-root-egress` lets the tenant reach root etcd and ingress |
| `ClusterReady` | Kubernetes `spec.cluster.name` with cert-manager and Gateway API addons, KubernetesNodes `<cluster>-md0`; waits for the control plane, addons and `minReplicas` Ready nodes, with the same remediation as tier clusters. With `spec.audit`, the API server audit flags, volume and mount are added once their Secret exists (see `AuditReady`) and removed when `spec.audit` is removed |
| `AuditReady` | With `spec.audit`: the source registration Secret `aep-audit-source-cp-<name>` in the audit namespace (token generated once, or `spec.audit.tokenSecretRef` key `token` in the operator namespace), Secret `aep-audit-apiserver` in the tenant namespace (audit policy, webhook kubeconfig to the forwarder Service, the forwarder CA from `--audit-ca-secret`), CiliumNetworkPolicy `aep-audit-egress` from the API server to the forwarder; `spec.audit.openChoreoAPI` also enables OpenChoreo's API audit records and registers their collection: a token of the aep-cp ServiceAccount `openchoreo-control-plane/aep-audit-log-reader` (pods and `pods/log` read only, part of the identity contract) minted by the operator, renewed before expiry and written to `aep-audit-source-oc-<name>` in the audit namespace. True once the forwarder reports a heartbeat of source `controlplane-<name>` (and `openchoreo-<name>`); `Disabled` without `spec.audit`; does not block other steps or hold `Ready`, see [audit.md](audit.md#control-plane-api-server-audit) |
| `AccessReady` | With the cluster's super-admin kubeconfig, only once or when the contract changes: ServiceAccount `kube-system/aep-operator`, a ClusterRole for OpenChoreo resources, namespaces, admission policies and RBAC, and a Role in `openchoreo-control-plane`; the token is stored in `<namespace>/operator-access-cp-<name>` and renewed before expiry |
| `PrerequisitesReady` | Mirror pull secret in `openchoreo-control-plane`, HelmReleases `aep-cp-kgateway-crds` and `aep-cp-kgateway`, GatewayParameters `aep-mirror-pull`. aep-cp itself runs no External Secrets |
| `OpenChoreoReady` | Cozystack Postgres `portal`, its credentials as `openchoreo-control-plane/aep-portal-db` and a selectorless Service `aep-portal-db` whose EndpointSlice points at the management ClusterIP of `postgres-portal-rw`; Secret `backstage-secrets` (session secret generated once and kept, client secret from `spec.oidc.portalClient.secretRef`, unused Jenkins key); optional ConfigMap `aep-oidc-ca`; HelmRelease `aep-cp-openchoreo-control-plane` |
| `GatewayReady` | Finds the management mirror of `cluster-gateway-external`, takes `spec.clusterGateway.host` or `--gateway-host-template`, adds it to the gateway certificate, restarts `cluster-gateway` once per new certificate serial (annotation `aep.aenix.io/server-cert-serial`) and reports `status.gateway.url` |
| `IngressReady` | Ingresses `aep-cp-public` (console and API, TLS from `clusterIssuer` or `tlsSecretRef`) and `aep-cp-deny-direct-logs` in the tenant namespace, backed by the mirror of `gateway-default`; waits for the TLS Secret |
| `SecretsReady` | The data plane secret backend: Cozystack OpenBAO `secrets` (Service `openbao-secrets`) in the tenant namespace, CCNP `aep-cp-<name>-openbao` admitting the operator namespace on port 8200, one-time initialization with a single unseal key share whose key and root token go to `<namespace>/openbao-cp-<name>`, and unsealing whenever OpenBao reports sealed; does not block `Hardened`, see [Data plane secret store](#data-plane-secret-store) |
| `SecretsAccessReady` | With Keycloak client management, OIDC sign-in to that OpenBao: Keycloak client `aep-openbao-<name>`, auth method `auth/oidc`, the OpenBao UI, Ingress `aep-cp-secrets` for `secrets.<domain>` and CCNP `aep-cp-<name>-openbao-ingress`; reports the address in `status.endpoints.secrets`; does not block `Hardened` but holds `Ready`, see [Signing in to OpenBao](#signing-in-to-openbao) |
| `ContentReady` | The content below; does not block `Hardened` |
| `Hardened` | Prunes chart-managed broad bootstrap bindings as below, without needing an Organization |

`Ready` is True when these steps succeed; `AuditReady` does not hold it, so a
forwarder outage does not take the control plane out of service. Status reports `outputs.kubeconfigSecretRef`,
`outputs.tenantNamespace`, `outputs.clusterName`, `endpoints` (with
`endpoints.secrets`, the OpenBao address people sign in to) and `gateway`.

### Content

`ContentReady` delivers what developers build with, as `spec.content` selects:

| Content | Delivered as | Selected by |
|---|---|---|
| ClusterResourceTypes `cozystack-kafka`, `cozystack-postgres`, `cozystack-redis` (embedded from `resource-types/`) | Server-side applied to aep-cp | `resourceTypes`; empty applies all |
| `aep-component-types` 0.3.0 | HelmRelease `aep-cp-aep-component-types`, `buildOrganizations` = the build organizations below | `componentTypes`, default `true` |
| `aep-builds` 0.3.0, `plane=control` | HelmRelease `aep-cp-aep-builds`: `organizations[]` = `{namespace: <org>, workflowPlane: nonprod}`, `registry.host` = `builds.registryHost`, `openchoreo.apiUrl` = `https://api.<domain>`, `openchoreo.tokenUrl` = `oidc.tokenURL` or `<issuer>/protocol/openid-connect/token` | `builds` set |

Both charts come from `oci://ghcr.io/tym83/aep/charts` at fixed versions,
pinned by digest through the release inventory and mirrored like the other
charts; they depend on `aep-cp-openchoreo-control-plane`. Build organizations
are the Organizations on this control plane that have `spec.vcs` (the build
credential source, see [VCS](vcs.md#in-platform-builds)) and whose OpenChoreo
namespace exists on aep-cp; Organization changes update the lists. The nonprod
WorkflowPlane, its secret store and the registry push robot stay
prerequisites; the publisher client is one too unless the operator manages
[Keycloak clients](#keycloak-clients). `builds.publisherClientIDTemplate` (Go template with
`.Organization`) may render the chart default `aep-<org>-publisher` or one ID
shared by all build organizations: the chart takes a single override.

Content switched off is removed when the control plane owns it: Flux uninstalls
a removed chart, and a deselected resource type is deleted from aep-cp, which
breaks resources still using it. `ContentReady` is True when everything
selected is applied and both releases are Ready. Existing ClusterResourceTypes
without the control plane label are adopted only when `spec.adoption.confirm`
is set; objects labelled for an Organization or another ControlPlane are never
adopted. Content failures hold `Ready` but not `Hardened`, so they do not stop
Organizations.

The chart values never disable TLS verification and set the bootstrap
mappings to the system clients only (portal catalog reader, FinOps, RCA,
observer), so hardening normally finds nothing to prune. A privately issued IdP
certificate is trusted by the portal through `spec.oidc.caBundleSecretRef`
(`NODE_EXTRA_CA_CERTS`); the chart offers no CA option for the OpenChoreo API,
so its JWKS endpoint needs a publicly trusted certificate.

The chart's authorization bootstrap hook Job sets no `imagePullSecrets`, and
Helm recreates its ServiceAccount `openchoreo-authz-bootstrap` on every hook
run. With an authenticated mirror (`--image-registry-mirror` and
`--registry-secret`) the operator adds `aep-mirror-pull` to that
ServiceAccount and deletes, once, each hook pod admitted before the patch that
fails to pull; the Job recreates it with the secret.

Objects the operator creates are labelled `aep.aenix.io/control-plane=<UID>`,
never with the Organization label; existing objects without that label are
never adopted, so the step reports the conflict. `spec.suspend` stops all
changes and deletion; the last conditions stay as they were.

Deleting a ControlPlane requires the annotation
`aep.aenix.io/confirm-delete=<name>` and is blocked while an Organization
references it (or would use it as `--default-control-plane` without legacy
flags). The operator then removes, one layer at a time, the content charts,
the control plane chart, kgateway, chart sources, Ingresses and the network policies, the cluster,
the OpenBAO application, the portal database, the tenant, the OpenBao keys Secret and the
operator credential. The portal
database is kept, and with it the tenant, until the annotation
`aep.aenix.io/delete-portal-database=true` is set or the database is deleted by
hand.

### Organizations on a ControlPlane

An Organization resolves its aep-cp once per reconciliation, and never switches
implicitly:

1. `spec.controlPlaneRef`, recorded in `status.controlPlaneRef` when accepted;
2. otherwise `--default-control-plane`, but only when no legacy kubeconfig
   (`--aepcp-kubeconfig-secret`, `--aepcp-kubeconfig`) is configured: with
   both, unreferenced Organizations stay on the legacy aep-cp;
3. otherwise the legacy `--aepcp-*` flags, exactly as before ControlPlanes.

On a ControlPlane the Organization connects with the scoped credential in
`status.outputs.kubeconfigSecretRef` (refused unless the Secret carries the
ControlPlane's label), finds the gateway mirror in the ControlPlane tenant
namespace, admits its tier agents to it and dials `status.gateway.url`; the
gateway CA, OpenChoreo objects, fleet data planes and deletion use the same
credential. Its tenants are created right away, but `ClustersReady` waits with
reason `ControlPlaneNotReady` (phase `Pending`) until the ControlPlane reports
`OpenChoreoReady`, `GatewayReady` and `Hardened` for its generation and has
published its credential and gateway. A missing default ControlPlane is
reported the same way. ControlPlane status changes requeue the Organizations it
serves.

An Organization is `Rejected` when `spec.controlPlaneRef` names a ControlPlane
that does not exist, or when a ControlPlane tenant namespace equals one of the
Organization's (`tenant-<org>`, `tenant-<org>-<tier>`); a ControlPlane is
`Rejected` for the same collision. Both stay rejected, whichever came first,
until one is renamed or removed; nothing already installed is deleted. The reference is
immutable once set. On an Organization that was already reconciled without one,
the operator accepts a new reference only with the annotation
`aep.aenix.io/adopt-control-plane=<name>` naming the same ControlPlane;
otherwise the Organization is `Rejected`.

### Data plane secret store

OpenChoreo resolves a component's SecretReferences through the ClusterSecretStore
named `default` in its data plane. The operator provides it for every tier
cluster of an Organization, with External Secrets Operator and a backend in the
Organization's control plane.

External Secrets Operator 2.0.1 is delivered like the other tier charts:
OCIRepository and HelmRelease `aep-external-secrets` in the tier tenant
namespace, released into `external-secrets` from the pinned, mirrored chart,
with pinned images and the mirror pull secret. It depends on no other release.
`external-secrets` is a platform namespace for the policy bundles. External
fleet clusters do not receive it.

The backend is the OpenBao of the ControlPlane (`SecretsReady`). For each tier
the operator, with that OpenBao's root token, keeps the following; people
reach the same paths by [signing in to OpenBao](#signing-in-to-openbao):

- a KV version 2 mount `aep/<org>/<tier>`, one per tier, so tiers and
  Organizations never share a path;
- policy `aep-<org>-<tier>-read` (read on `data/*`, read and list on
  `metadata/*` of that mount), policy `aep-<org>-<tier>-write` (create,
  read, update and delete there) for the people who manage the tier's secrets,
  and policy `aep-<org>-<tier>-list` (read and list on `metadata/*` only) for
  the people who may see which secrets exist but not their values;
- a JWT auth method at `auth/aep/<org>/<tier>` that validates the tier
  cluster's service account tokens offline against its issuer and signing keys,
  which the operator reads from the tier's `/.well-known/openid-configuration`
  and `/openid/v1/jwks` on every reconciliation, and role `external-secrets`
  bound to audience `aep-openbao` and subject
  `system:serviceaccount:external-secrets:aep-secret-store`, issuing 10-minute
  tokens with the read policy only.

In the tier cluster it creates ServiceAccount
`external-secrets/aep-secret-store` and ClusterSecretStore `default` (Vault
provider, KV v2, path `aep/<org>/<tier>`, JWT auth with a token of that
ServiceAccount). Tier pods cannot resolve management Service names, so the
store dials `http://<ClusterIP of openbao-secrets>:8200`; CCNPs
`aep-<org>-secrets-egress` and `aep-<org>-secrets-ingress` admit the
Organization's tier namespaces to the OpenBao pods on that port only. The
store holds no credential: External Secrets requests a short-lived token for
the ServiceAccount at each login, and OpenBao accepts it only for that tier's
role. A store or ServiceAccount that exists without the Organization's label
is never adopted.

`SecretStoreReady` is True when every tier's store reports Ready, that is,
External Secrets has logged in to OpenBao with it. It does not block the
steps after it, but a failure keeps the Organization `Pending`. On a legacy
aep-cp the operator still installs External Secrets and reports
`SecretStoreReady=False` with reason `NoSecretBackend` without holding the
phase: create `default` by hand there.

A component references a secret of its tier through an OpenChoreo
SecretReference: `remoteRef.key` is the path inside the tier mount and
`property` the field, for example `remoteRef.key: db-password` and
`property: value` for `bao kv put -mount=aep/acme/prod db-password value=...`.
The same reference resolves against `aep/<org>/nonprod` in nonprod and
`aep/<org>/prod` in production. The organization repository may hold such
references; see [Secrets for components](gitops.md#secrets-for-components).
Deleting an Organization removes its tiers' auth methods, policies, KV mounts
and OIDC roles, with the secrets in them, after its OpenChoreo resources.

### Signing in to OpenBao

People write a tier's secrets with their AEP identity. With
`--keycloak-enabled` and `--keycloak-manage-clients`, `SecretsAccessReady`
keeps for each managed ControlPlane:

- a confidential Keycloak client `aep-openbao-<name>` with the standard flow
  only, marked with attribute `aep.aenix.io/control-plane=<name>`, the realm
  scope `groups` and the redirect URIs of the CLI
  (`http://localhost:8250/oidc/callback`, `http://127.0.0.1:8250/oidc/callback`)
  and the UI (`https://secrets.<domain>/ui/vault/auth/oidc/oidc/callback`).
  OpenBao, not the CLI or the browser, redeems the authorization code, so the
  client secret stays inside OpenBao, which never returns it. A client of the
  same name owned by an Organization or another ControlPlane is refused; one
  without an owner is adopted;
- the OIDC auth method `auth/oidc`, listed on the sign-in page, whose
  discovery URL is `spec.oidc.issuer` (with `spec.oidc.caBundleSecretRef` as
  its CA). OpenBao fetches the discovery document from that public address;
- the OpenBao UI and Ingress `aep-cp-secrets` for `secrets.<domain>`: TLS
  terminates on the management ingress (a certificate from
  `spec.ingress.clusterIssuer` in Secret `aep-cp-secrets-tls`, or the
  `tlsSecretRef` Secret, which must then cover the host), and HTTP goes to
  Service `openbao-secrets` on port 8200. CCNP `aep-cp-<name>-openbao-ingress`
  admits the `ingress-nginx` pods of namespace `spec.ingress.className`, where
  Cozystack runs the controller of that class.

Every Organization on the ControlPlane adds one OIDC role per AEP role that
has secret access, named after the role's Keycloak group and bound to its
members through the `groups` claim (with and without the leading slash). The
ID token's audience must be `aep-openbao-<name>`; the token is named after
`spec.oidc.usernameClaim` and lives one hour, at most eight.

| OIDC role | Policies | Access |
|---|---|---|
| `aep-<org>-platform`, `aep-<org>-admin` | `aep-<org>-<tier>-write` of every tier | create, read, update and delete every tier's secrets |
| `aep-<org>-developer` | `aep-<org>-nonprod-write` | the same in nonprod only; no production path |
| `aep-<org>-auditor` | `aep-<org>-<tier>-list` of every tier | list secret names and read their metadata; no values |

Approvers get no role. To sign in with the CLI:

```bash
export BAO_ADDR=https://secrets.<domain>
bao login -method=oidc role=aep-acme-developer
bao kv put -mount=aep/acme/nonprod db-password value=...
```

`bao login` opens the browser for the Keycloak sign-in and listens on
`localhost:8250` for the callback. In the UI at `https://secrets.<domain>`,
choose OIDC, enter the role and sign in.

Without Keycloak client management `SecretsAccessReady` is True with a
message saying that only the root token reaches OpenBao, the UI stays off and
nothing is published. Switching management off later leaves the client, the
auth method and the Ingress in place. Deleting the ControlPlane deletes its
client after OpenBao.

### Break-glass access to OpenBao

The root token in `aep-system/openbao-cp-<name>` is the break-glass
credential: use it only when OIDC sign-in is unavailable, for example when
Keycloak is down. Read it from the Secret, reach OpenBao through
`kubectl -n <tenant namespace> port-forward svc/openbao-secrets 8200`, and
issue a short-lived scoped token instead of working as root, for example
`bao token create -policy=aep-acme-prod-write -ttl=1h`.

Back up `aep-system/openbao-cp-<name>`: it holds the only unseal key and the
root token. Losing it while OpenBao is sealed loses the stored secrets. If
OpenBao was initialized but the Secret is missing, `SecretsReady` says so;
delete OpenBAO `secrets` in the tenant namespace to start over.

### Gateway host in air gaps

Without `spec.clusterGateway.host` the gateway host comes from
`--gateway-host-template`, by default `nip.io`, which needs public DNS. Set a
fixed host such as `cluster-gateway.<name>.aep.internal` for air-gapped
installations: it goes into the gateway certificate, and every tier cluster of
the Organizations on this control plane resolves it to the management mirror
ClusterIP of the gateway. The operator adds that entry through the Kubernetes
application's `addons.coredns.valuesOverride`: a separate CoreDNS server block
for the host in the coredns chart's `extraConfig` (Cozystack v0.36 or later),
next to the unchanged Cozystack Corefile. External fleet clusters do not get
this entry; they need a DNS record for the host in corporate DNS.

## Kafka

Cozystack's Kafka application has no client authentication, so the bridge does
not use it. Allowing `Kafka` in `services.allowedKinds` makes the bridge render
Strimzi resources inside the tier application cluster, in `aep-kafka`, where the
operator-delivered Strimzi 0.50.0 watches only its own namespace:

- `Kafka <name>` (KRaft, node pools) with a single internal listener on 9093
  that requires TLS and SCRAM-SHA-512 and whose NetworkPolicy admits only the
  claim namespace; `simple` authorization. Internal topic replication factors
  are `min(replicas, 3)`, `min.insync.replicas` is 1 below three brokers, else 2.
- `KafkaNodePool <name>-pool` with combined controller/broker nodes, a
  persistent claim of `size` (`deleteClaim` only when the claim is not retained)
  and requests/limits from `resourcesPreset`: one CPU unit is 250m and one memory
  unit 128Mi on the tier ceiling scale, at least 1Gi.
- One `KafkaTopic` per requested topic (object `<name>-<topic>`, topic name
  `<topic>`), and `KafkaUser <name>-app` allowed Read, Write, Describe and
  DescribeConfigs on exactly those topics plus Read and Describe on consumer
  groups prefixed `<name>-`. No cluster permissions are granted.

`<name>` is the claim's application name (at most 26 characters, shortened with
a hash suffix if a longer one ever appears) so broker pod names stay DNS labels.
The bridge server-side applies these objects with the `aep.aenix.io/managed-by`
label and claim UID annotation, refuses foreign objects, and is limited by a
Role and an admission policy to bridge-managed Strimzi objects in `aep-kafka`.
`Ready` requires the Kafka, every topic and the user to report Ready for their
current generation and the node pool to have all requested nodes. The
connection Secret `<claim>-conn` holds `bootstrap.servers`, `host`, `port`,
`username`, `password`, `sasl.jaas.config`, `security.protocol` (`SASL_SSL`),
`sasl.mechanism` (`SCRAM-SHA-512`), `topics`, `ca.crt` and `uri`; clients connect
to `<name>-kafka-bootstrap.aep-kafka.svc.cluster.local:9093` directly. Topics
removed from a claim are deleted unless the claim is retained, in which case they
are marked `aep.aenix.io/orphaned=true` like the cluster on claim deletion.
Kafka has no Cozystack backup class: a tier backup policy is reported as
`BackupReady=False/NotSupported`. Strimzi operands use the restricted Pod Security
provider; with an authenticated mirror, Strimzi passes `aep-mirror-pull` to broker
and entity operator pods. External fleet clusters do not receive Strimzi.

## Deletion and recovery

Deletion requires `aep.aenix.io/confirm-delete=<organization-name>`. Before starting,
list Components and Projects on aep-cp and ServiceClaims in every existing tier; any object or
failed read blocks deletion and reports its identity/reason. Retained Postgres or
Redis applications, and Kafka clusters left in a tier's `aep-kafka` namespace,
also block deletion to prevent loss through tenant removal.
An organization repository is stopped first: its Kustomization is
switched to orphan what it applied and deleted, so Flux no longer recreates
the Components and Projects that block deletion.
Persist the successful preflight, then delete owned OpenChoreo resources, remote
HelmReleases/sources, CCNPs, bridges/RBAC, workers/clusters, child tenants, parent,
organization namespace, admission rules and management credentials, waiting for
each dependency layer. UID preconditions protect against replacement races.
The organization admission rules do not apply to updates of an object that is
already being deleted, so garbage collection and OpenChoreo cleanup can release
their finalizers. Only the operator can start deletion of reserved objects. Deletion re-applies these rules
first, which also fixes organizations created by older releases.

Stop user writes before confirming deletion. Stage 1 does not provide an atomic
cross-cluster write freeze; the deletion preflight is not a transaction. Deletion
removes the user access RoleBindings in `tenant-<org>` and `cozy-public` and the
component access Role and RoleBindings in `tenant-<org>`; those in tier
namespaces and clusters go with them. With client management, the owned
Keycloak clients are deleted too; an unreachable Keycloak holds deletion until
it answers or client management is switched off. Keycloak groups and identity
provider mappers remain for audit and cleanup by an administrator.

If an operator token expires during a long outage, remove only the matching owned
`operator-access-<org>-<tier>` Secret to explicitly request super-admin bootstrap
again. Never delete an agent CA Secret as a routine retry: that changes trust.
Back up these CA Secrets; they hold the only copy of each CA key.

## Agent certificates and CA rotation

The cluster agent of a tier authenticates to the aep-cp cluster gateway with a
client certificate signed by the tier's agent CA. The CA key stays on
management in `aep-system/agent-ca-<org>-<tier>`; the tier cluster never
receives it, so an administrator of the tier cannot mint agent identities.

**Signing.** The operator delivers the openchoreo-data-plane chart with a Flux
post-renderer that removes the chart's CA Issuer and points the agent
Certificate `cluster-agent-dataplane-tls` at the issuer
`AgentSigner/agent` (group `aep.aenix.io`). No controller in the tier serves
that issuer; its CRD, installed with the bootstrap contract, only lets
cert-manager resolve the signer name. On every reconcile the operator lists
CertificateRequests in `openchoreo-data-plane`, and for each open request of
that issuer it either approves and signs it or denies it. A request is signed
only if all of these hold:

- it belongs to Certificate `cluster-agent-dataplane-tls` and was created by a
  service account named `cert-manager`;
- the subject is exactly `CN=<org>-<tier>, O=OpenChoreo`, without other
  attributes or subject alternative names;
- the usages are `client auth`, optionally with `digital signature` and
  `key encipherment`, and the request asks for no CA certificate, no basic
  constraints with `CA:TRUE`, no extended key usage other than client
  authentication and no key usage other than digital signature and key
  encipherment; unknown critical extensions are refused;
- the key is RSA of at least 2048 bits, ECDSA P-256/P-384 or Ed25519, and the
  request signature verifies.

The leaf takes its subject and usages from these rules, never from the
request. Its lifetime is the requested duration capped at 90 days and at the
CA's expiry. A request approved by another approver is still checked and
marked failed if it breaks the rules.

The operator's tier credentials gain only what this needs: `list` on
CertificateRequests and `update` on their status in `openchoreo-data-plane`,
`approve` on the single signer
`agentsigners.aep.aenix.io/openchoreo-data-plane.agent`, and `delete` on the
Secret `aep-agent-ca` for the upgrade below.

**Rotation.** The operator rotates each CA without an outage, and the
`AgentCAReady` condition of the Organization reports the state of every tier:

1. When a third of the CA lifetime remains (one year for the three-year CA), a
   new CA is generated and added to the DataPlane `clientCA` bundle and to
   `aep-agent-ca`; the old CA keeps signing (reason `NextCAStaged`).
2. Seven days later the new CA starts signing. The old CA certificate stays in
   the bundle while its key is removed from management (reason
   `PreviousCATrusted`). Agents move to the new CA at their next renewal.
3. 91 days after the switch, when every leaf of the old CA has expired, the old
   certificate leaves the bundle (reason `Active`).

A CA that expires within the seven-day staging period is replaced at once.
External fleet clusters follow the same lifecycle; their leaf is reissued on
management as soon as it no longer chains to the signing CA.

**Upgrade from an older operator.** Older releases stored the CA key in the
tier Secret `aep-agent-ca` (type `kubernetes.io/tls`) for the chart's CA
Issuer. After the upgrade the operator reinstalls the bootstrap contract once,
updates the data plane release and signs the agent's new request. It replaces
the legacy Secret with a certificate-only `Opaque` Secret only when the data
plane HelmRelease with the post-renderer is Ready and `cluster-agent-tls`
carries a leaf issued through `AgentSigner` that chains to the tier CA. Until
then `AgentCAReady` has reason `LegacyKeyInCluster`.

## Still manual / follow-up

- DNS records for `console.<domain>` and `api.<domain>`, the IdP realm and its
  identity provider, trust of that realm by the management and tier API servers,
  the portal and CLI clients and per-organization
  service clients (publisher, change), and review of unsafe bindings without
  chart management labels. A legacy aep-cp additionally needs its installation,
  SAN configuration/restart and OIDC by hand.
- CA rollover/CSR signing, decommission workflow, and environment-removal
  migration are follow-ups. Removed
  environments are not pruned automatically; removal requires platform review.
- Live end-to-end installation and isolation testing remain required. Unit tests
  and Helm rendering do not validate the stand's runtime APIs or CEL admission.

See [known gaps](known-gaps.md) for upstream and credential dependencies.

## External fleet

The optional fleet reconciler runs in the same operator with its own queue.
See [fleet](fleet.md) for approved assignments, OCM hub isolation, outbound-only
ManifestWork delivery, bootstrap and readiness gates. Tenant clusters retain the
existing Flux path. See [VCS](vcs.md) for the optional installation-wide GitLab
profile; the operator never deploys GitLab per organization.

## SRE agent

An optional `Organization.spec.sreAgent` makes the operator run the OpenChoreo
SRE agent in `aep-<org>`:

```yaml
spec:
  sreAgent:
    llm:
      baseUrl: https://llm.example.org/v1
      modelName: model-name
    secretName: sre-runtime
    reportBackend: postgresql # optional; chart default
```

Supply `sre-runtime` in `aep-<org>` with `RCA_LLM_API_KEY` and `SQL_BACKEND_URI`.
The operator never writes this Secret. With `keycloak.manageClients`, it manages
`aep-<org>-sre-agent` using the same ownership and adoption rules as ITSM clients,
reads its existing secret without regenerating it, and writes the separate
`aep-<org>-sre-agent-client` Secret (`client-id`, `client-secret`, `token-url`).
The chart's optional `oauthClientSecret: {name, key}` supplies that credential to
both containers. Without this value, `OAUTH_CLIENT_SECRET` still comes from
`secretName`, preserving manual installations.

MCP validates the token's issuer, signature, expiry and audience (`aep-mcp`),
then resolves the organization from the verified `client_id` claim. The operator
adds an audience mapper and a client-local hardcoded `client_id` mapper, also
supporting Keycloak versions predating the service-account claim spelling change.
No extra groups or roles are granted. The agent's inbound `jwt.audience` is a
separate setting and does not change the outbound MCP audience.

Set operator values `sreAgent.mcpUrl`, `sreAgent.jwt.{issuer,audience,jwksUrl}` and
optionally `sreAgent.oauth.tokenUrl` (default: the configured Keycloak realm).
`sreAgent.chart.{name,version,sourceRef}` selects the chart, with the operator
chart's version as the default. The HelmRelease and Helm release are both named
`sre-agent`, with storage namespace `aep-<org>`, so Flux adopts an existing
hand-installed release with that identity. Values for organization, OAuth,
JWT, LLM, report backend and image mirror are derived from the spec and operator
settings; Flux drift detection and retry behavior match the ITSM bridge.

The operator also creates `aep-<org>-sre-agent` NetworkPolicy in
`componentAccess.mcp.serviceAccountNamespace`. It admits TCP 8443 only from
`aep-<org>` pods matching `componentAccess.mcp.agentLabels` (default
`app.kubernetes.io/name: aep-sre-agent`) to the `cozystack-mcp` pods of
`componentAccess.mcp.release`. Match those labels with the MCP chart's
`networkPolicy.agentLabels`. The chart's static `organizations` list remains
supported for manual agents, but is no longer needed for managed agents.

`SREAgentReady` is True/NotConfigured without the spec, Pending while Flux
installs, False/ReleaseFailed with Flux's failure, and True when the current
release is Ready. Invalid specs and missing operator settings have their own
reasons. Like `ITSMBridgeReady`, this condition never holds the Organization
phase. Removing the spec or deleting the Organization removes the owned network
policy and HelmRelease, waits for Flux uninstallation, and removes the owned
client Secret and agent pull Secret. The shared organization namespace `aep-<org>`
is never deleted by SRE agent cleanup, even when the operator created it: fleet
bootstrap ServiceAccounts and Secrets for external clusters also live there.
New namespaces carry only organization ownership, with no deletable agent marker;
pre-existing namespaces are never adopted. Namespace deletion admission remains
ITSM-only and rejects namespaces carrying the legacy SRE marker. Other owners'
objects and fleet bootstrap credentials remain.
