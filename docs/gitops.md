# Platform repository (GitOps)

The platform repository lets a Git repository, read by Flux on the Cozystack
management cluster, run AEP: the operator and its components, ControlPlanes,
Organizations (with their ITSM bridges), RateCards and external cluster
assignments are objects in Git, and a merge into the protected branch is how they change. The
portal and the change service keep working beside it; they write the same
objects through their own approval paths. An
[organization repository](#organization-repository) does the same for the
OpenChoreo objects of one Organization in non-production.

A complete reference layout lives in
[`examples/gitops/platform`](../examples/gitops/platform). Copy it into a new
repository, replace the `example.org` values and the placeholders, and follow
the bootstrap below. `go test ./examples/...` builds the example the way Flux
does and checks it; run the same test against your copy when you change the
layout.

## Layout and ordering

```text
bootstrap/                 namespace aep-gitops, GitRepository, root Kustomization
clusters/management/       settings, namespaces, fleet identity, one Flux Kustomization per directory
sources/                   HelmRepository "aep" for the AEP charts (OCI)
secrets/sops/              input Secrets, SOPS-encrypted
secrets/external-secrets/  the same Secrets as ExternalSecrets (alternative)
operator/                  HelmRelease aep-operator
components/                HelmReleases aep-change, aep-read-api, cozystack-mcp
control-planes/            ControlPlane objects
rate-cards/                RateCard objects
organizations/             Organization objects
fleet/                     ExternalCluster objects with source GitOps
CODEOWNERS                 review rules that make a merge an approval
```

All Flux objects live in the `aep-gitops` namespace, so Cozystack's own Flux
objects stay untouched and the namespace is the boundary for who may write
Flux objects for AEP. The root Kustomization `aep-platform` applies
`clusters/management`, which includes `bootstrap/` and therefore manages
itself after the first apply.

`clusters/management/platform.yaml` defines one Flux Kustomization per
directory and orders them with `dependsOn`:

| Kustomization | Depends on | Notes |
|---|---|---|
| `aep-sources` | | chart source |
| `aep-secrets` | | input Secrets; SOPS decryption |
| `aep-operator` | sources, secrets | waits for the release; installs and upgrades the CRDs |
| `aep-components` | operator | waits for the releases |
| `aep-control-planes` | operator | never pruned |
| `aep-rate-cards` | operator | |
| `aep-organizations` | control planes, rate cards, components | never pruned |
| `aep-fleet` | organizations | runs as `aep-fleet-gitops` |

The custom resources are applied without waiting for their readiness: the
operator already orders its own work, and an Organization waits with reason
`ControlPlaneNotReady` until its ControlPlane is ready. The fleet Kustomization
retries until the operator has created the organization namespace
`tenant-<org>`.

ControlPlanes and Organizations are never pruned. Removing an Organization
decommissions its tenants and clusters and needs a maintenance window (see
[known gaps](known-gaps.md)), so deleting its file only stops Flux from
managing it. Delete the object explicitly with `kubectl delete` when the
window is open, then remove the file.

## Settings and the release registry

One ConfigMap, `aep-gitops/aep-platform-settings`, holds the values that
change with a release or an installation, and every Kustomization that needs
them substitutes them through `postBuild.substituteFrom`:

| Key | Purpose |
|---|---|
| `AEP_VERSION` | build version of the AEP images (`global.aepVersion`), e.g. `v0.3.0` |
| `AEP_CHART_REGISTRY` | OCI repository of the AEP charts, `ghcr.io/tym83/aep/charts` |
| `AEP_IMAGE_REGISTRY` | image mirror prefix (`global.imageRegistry`); empty pulls from upstream |

For an air-gapped installation, mirror the release as described in
[airgap.md](airgap.md) and change the two registry values: the chart
repository becomes `<mirror>/ghcr.io/tym83/aep/charts` (the mirror keeps
upstream hosts as path components) and the image prefix becomes `<mirror>`,
for example `registry.example.com/aep`. For an authenticated or private-CA
mirror, uncomment `secretRef` and `certSecretRef` in
`sources/helmrepository.yaml` and create those Secrets in `aep-gitops`; the
operator's own `registrySecret` and `registryCASecret` values still configure
the sources it creates for organizations.

## Input secrets

The operator and the bridges read Secrets that nobody but an administrator
can provide: the Keycloak account of the operator, the portal client of a
ControlPlane, the VCS tokens of each Organization (labelled
`aep.aenix.io/organization=<org>`, see [vcs.md](vcs.md)) and the ITSM bridge
credentials: the vendor credentials and inbound HMAC keys in the bridge
namespace that `spec.itsm.credentialsSecret` names. The repository holds them in one of two ways; neither puts a
secret value into Git in clear text, and the example files hold only
`REPLACE_WITH_` placeholders.

**SOPS (default, no extra components).** Flux kustomize-controller decrypts
SOPS-encrypted manifests itself. Create an age key, store its private half in
the cluster once and put its public half into `.sops.yaml`:

```sh
age-keygen -o aep.agekey
kubectl -n aep-gitops create secret generic sops-age \
  --from-file=age.agekey=aep.agekey
# Fill in a Secret, then encrypt it in place before committing:
sops --encrypt --in-place secrets/sops/operator.yaml
```

Keep `aep.agekey` in your secret manager and delete the local file. Only the
`data` and `stringData` fields are encrypted, so reviewers still see which
Secret changes.

**External Secrets Operator.** When ESO runs on the management cluster and
already reads your store, point `aep-secrets` at `./secrets/external-secrets`
and remove its `decryption` block. The ExternalSecrets create the same Secrets
from a `ClusterSecretStore` (named `corporate-secrets` in the example). The
Cozystack management cluster does not ship ESO; installing it there is a
platform decision outside AEP.

Secrets the operator writes itself stay out of Git: with
`keycloak.manageClients` it creates the per-organization change, Argo CD,
publisher, ITSM and SRE agent client credentials (see
[operator.md](operator.md#keycloak-clients)).

## ITSM bridges

The platform repository needs no HelmRelease for an organization's ITSM
bridge. The Organization carries `spec.itsm` (adapter, vendor URL, the name of
the credentials Secret and the adapter keys), and the operator creates the
namespace `itsm-<org>`, the Keycloak client `aep-itsm-<org>` and the Flux
HelmRelease `itsm` that installs the bridge (see
[ITSM bridge](operator.md#itsm-bridge)). The repository keeps only the
credentials Secret in `secrets/`, without `AEP_CLIENT_SECRET`, which the
operator provides. `clusters/management/namespaces.yaml` declares the bridge
namespace, so the Secret can be applied before the operator runs; the operator
uses an existing namespace without adopting it. The operator values
`itsm.aepUrl` and `itsm.confirmationUrl` (and `itsm.aepAudience` when the change
service checks an audience) are set once in `operator/helmrelease.yaml`.

An installation that kept bridge HelmReleases in an `itsm/` directory moves to
`spec.itsm` in one merge request: remove the HelmRelease and its Kustomization,
which uninstalls that release, and add `spec.itsm` to the Organization. A
bridge installed by hand as release `itsm` in `itsm-<org>` is taken over in
place instead.

## External clusters from Git

An `ExternalCluster` normally records the cluster-attach ChangeRequest that
approved it (`changeRequestRef`, see [fleet.md](fleet.md)). In the platform
repository it carries `source: GitOps` instead, and the approval is the review
of the merge request that added the file. The CRD requires exactly one of the
two fields and keeps both immutable.

The operator chart value `fleet.gitops.serviceAccounts` lists the service
accounts that may write such assignments:

```yaml
fleet:
  gitops:
    serviceAccounts:
      - {namespace: aep-gitops, name: aep-fleet-gitops}
```

For these accounts the chart renders a ClusterRole on `externalclusters`, its
binding, and the ValidatingAdmissionPolicy `aep-externalcluster-gitops` with a
binding that denies:

- any create or update of an assignment with `source: GitOps` (new or old
  object) by an identity that is not listed;
- any create, update or delete of an assignment without `source: GitOps` by a
  listed identity.

The operator's own account is exempt, so it can manage its finalizer and
delete the assignments of a deleted Organization. Deletion of a GitOps
assignment by other identities stays open so that an approved `cluster-detach`
change still works; Flux recreates the file's object afterwards unless the
file is removed as well. The chart also passes the list to the operator as
`--fleet-gitops-identities`.

The fleet reconciler and `aep-fleet join` accept a GitOps assignment only while
the policy and its binding exist, fail closed, are type-checked by the API
server and are not narrowed by selectors, and the reconciler also requires the
policy's identities to equal its flag. The assignment must have the shape an
approved change would produce: namespace `tenant-<org>`, cluster profile
`aep-<org>/<name>`, no change reference, and an environment the Organization
declares with the same tier and `dataPlane: {external: <name>}`. Anything else
is quarantined like a tampered change-backed assignment.

Use a dedicated account. The `aep-fleet` Kustomization impersonates
`aep-fleet-gitops` through `spec.serviceAccountName` and applies nothing but
ExternalClusters; the account has no other rights. Do not list the
kustomize-controller's own account: every Kustomization without a service
account runs as that identity, so listing it would let any of them write
assignments. Flux impersonates an account from the Kustomization's own
namespace, so restrict who may create or change Kustomizations in
`aep-gitops`; with Flux's `--no-cross-namespace-refs` they also cannot borrow
another namespace's sources.

Because Git replaces the change service here, its separation of duties must
come from the repository. Protect the main branch, require code-owner review,
and use the example `CODEOWNERS`: changes under `fleet/` need an approval from
`aep-platform-team` and from `aep-security`, matching the platform and distinct
security approval the change service requires for prod or regulated clusters.
Configure the branch protection so the author's own approval does not count.
The security review also covers the evidence listed in
[fleet.md](fleet.md#approval-and-admission-boundary).

To detach a Git-managed cluster, drain its workloads and remove its file;
Flux deletes the object and the operator performs the ordered cleanup. To
change an assignment, remove it, wait for the detach to finish and add a new
one, because its fields are immutable.

## Organization repository

The platform repository runs AEP itself. An organization repository lets the
developers of one Organization manage their OpenChoreo objects in Git as
well: Projects, Components, Workloads, Resources, the SecretReferences their
components consume and the release bindings of non-production environments. Flux applies the repository to the
organization namespace on the OpenChoreo control plane, so a merge does what
a developer otherwise does through the OpenChoreo API, Backstage or the CLI.
Production is out of reach of Flux on purpose: it goes through change
requests, and the [production](#production) directory of the same repository
is how a merge request requests them.

The Organization declares the repository next to its VCS settings:

```yaml
spec:
  vcs:
    provider: gitlab
    url: https://git.example.org
    groupPath: engineering/acme
    credentialsSecretRef: {name: acme-vcs}
    readCredentialsSecretRef: {name: acme-vcs-read}
  gitops:
    repository: openchoreo     # engineering/acme/openchoreo; a single name on GitHub
    branch: main               # default main
    path: ./                   # default the repository root
    interval: 5m               # 1m to 24h, default 5m
    suspend: false             # true stops applying new revisions
```

The repository must lie inside the VCS allow-list `<origin>/<groupPath-or-org>/`,
so the field takes a path inside the group, not a URL; the CRD and the
operator reject `..` segments and Gitea. Flux reads it with
`readCredentialsSecretRef` (see [vcs.md](vcs.md#organization-repository)).

A reference layout lives in
[`examples/gitops/organization`](../examples/gitops/organization): a project,
a component with its workload deployed to dev by `autoDeploy`, a Postgres
resource bound to dev, a SecretReference the workload reads an API key
through, and their declared production state in
`production/`. Files carry no namespace, because the Kustomization
sets it. `go test ./examples/...` runs every object through the operator's
GitOps admission as the impersonated identity and, when the pinned OpenChoreo
chart is in `release/.cache`, validates it against the OpenChoreo CRDs.

### Projects in dev

The repository does not need a ProjectReleaseBinding for its projects. The
operator binds every Project to the first environment of its pipeline when
that environment is nonprod, using the release in
`Project.status.latestRelease`, and moves the binding along as the project
changes (see [project bindings](operator.md#project-bindings)). A binding
declared in the repository still works and takes precedence: the operator
leaves bindings it did not create untouched, so a repository that pins a
release keeps it. Removing such a binding from the repository makes Flux
prune it, and OpenChoreo deletes the project's dev namespace with it. The
operator creates its own `<project>-<env>` binding at the next Organization
resync, within a minute, and OpenChoreo then recreates the namespace and
redeploys the components; plan the removal for a moment when a short dev
outage is acceptable.

### Delivery and identity

The operator creates four objects named `aep-gitops-<org>` in the management
namespace that holds the organization's control plane cluster
(`tenant-aep-cp` for a legacy aep-cp, the ControlPlane's tenant namespace for
a managed one): the read credential Secret, a ServiceAccount without a token,
a `GitRepository`, a `Kustomization` and the kubeconfig Secret
`aep-gitops-<org>-kubeconfig`. The operator derives that kubeconfig from the
cluster's `kubernetes-<cluster>-admin-kubeconfig` Secret (`super-admin.svc`)
and points it at the Service ClusterIP, keeping certificate verification on
the Service host name: Cozystack runs kustomize-controller on the host network,
where Service names do not resolve. The Kustomization uses it with
`targetNamespace: <org>` and
`serviceAccountName: aep-gitops-<org>`. kustomize-controller then
impersonates `system:serviceaccount:<management namespace>:aep-gitops-<org>`
on the control plane. That account exists only as a name there: nobody can
mint a token for it, and only the super-admin credential can act as it.

Before creating the Flux objects, the operator gives the identity its rights
in the organization namespace on the control plane, admission first:

| Object | Content |
|---|---|
| ValidatingAdmissionPolicy `aep-<org>-gitops-kinds` | any API group and resource: only `openchoreo.dev` projects, components, workloads, resources, secretreferences and the four release binding kinds, only in namespace `<org>` |
| ValidatingAdmissionPolicy `aep-<org>-gitops-bindings` | releasebindings, resourcereleasebindings, projectreleasebindings and endpointreleasebindings: `spec.environment` of the new and the old object must be a nonprod environment of the Organization; this covers create, update and delete |
| ValidatingAdmissionPolicy `aep-<org>-gitops-secretreferences` | secretreferences: `spec.targetPlane`, when set, must be a DataPlane or ClusterDataPlane |
| ValidatingAdmissionPolicy `aep-<org>-gitops-autodeploy` | components: `autoDeploy` only when the first environment of the pipeline is nonprod |
| Role and RoleBinding `aep-gitops` in `<org>` | `get, list, create, update, patch, delete` on the same nine OpenChoreo resources |

The policies match the GitOps identity by user name, fail closed, are bound
without selectors and must pass API server type checking before the
operator binds them. The organization policies that apply to every identity
except the operator still apply too: platform objects, operator roles and
bindings, `aep-*` SecretReferences, references to `vcs-` keys and cascading
deletion of Projects, Components and Resources stay denied. The identity therefore has the rights of
a developer, restricted to non-production, and none of the change path:
production bindings are written only by the change controller through the
OpenChoreo API as `aep-change-<org>`.

### Status and failures

`GitOpsReady` follows the Kustomization: True with `Applied revision
<branch>@sha1:<commit>`, False with reason `ReconciliationFailed` and the
Kustomization's message, `SourceFailed` when the GitRepository cannot fetch,
and `Pending` until the first apply. A suspended repository reports its last
applied revision. The condition does not hold the Organization's phase: the
repository content belongs to the developers.

Flux validates a revision with a server-side dry run before applying it, so
a production binding, an `aep-*` SecretReference or an object in another namespace
fails the whole revision and nothing of it is applied. The message names the
object and the policy, for example "Production goes through change requests".
Inspect it with `kubectl -n <management namespace> get kustomization
aep-gitops-<org>` or the Organization's conditions.

Removing a file prunes its object. Projects, Components and Resources are an
exception: their deletion needs an operator-reviewed decommission, so
removing one from Git fails the Kustomization until the file is restored.
Mark such an object with `kustomize.toolkit.fluxcd.io/prune: disabled` in Git
first when it should leave the repository but stay in OpenChoreo.

### Secrets for components

A component consumes a secret through an OpenChoreo SecretReference, which
the repository holds next to the Workload. The reference names a key in the
OpenBao mount of the tier the component runs in, and the value never appears
in Git:

```yaml
apiVersion: openchoreo.dev/v1alpha1
kind: SecretReference
metadata:
  name: checkout-payment-gateway
spec:
  template: {type: Opaque}
  data:
    - secretKey: api-key
      remoteRef: {key: checkout/payment-gateway, property: api-key}
```

The Workload reads it with `valueFrom.secretKeyRef` (`name` is the
SecretReference, `key` its `secretKey`). In each data plane OpenChoreo turns
the reference into an ExternalSecret of ClusterSecretStore `default`, which
reads `aep/<org>/<tier>`: the same reference yields the nonprod value in dev
and stage and the prod value in production. A person writes the value after
[signing in to OpenBao](operator.md#signing-in-to-openbao):

```bash
export BAO_ADDR=https://secrets.<domain>
bao login -method=oidc role=aep-acme-developer
bao kv put -mount=aep/acme/nonprod checkout/payment-gateway api-key=...
```

Developers write nonprod values only; platform engineers and administrators
write production values (`role=aep-acme-platform`). Until a value exists, the
ExternalSecret reports the missing key and the workload's Secret stays
absent.

Granting references to the repository does not widen what developers can
read. A reference resolves only against the mount of the tier where the
component is deployed, developers already read and write the nonprod mount,
and a component reaches production only through an approved change request.
The repository's references must resolve in data planes
(`aep-<org>-gitops-secretreferences`): the workflow plane's store holds the
operator's VCS credential, and `aep-*` names and `vcs-` keys stay reserved
for the operator.

### Removing the repository

Removing `spec.gitops` never deletes developer objects. The Kustomization is
created with `deletionPolicy: Orphan`; before deleting it the operator also
sets `prune: false` and `suspend: true`, which keeps older Flux versions from
collecting the objects. After the Kustomization is gone the operator deletes
the GitRepository, the Secret and the ServiceAccount, then the admission
policies and finally the Role and RoleBinding. The OpenChoreo objects stay in
the organization namespace and are managed through the API from then on.
Deleting the Organization stops the repository the same way before its
preflight, since Flux would otherwise recreate the Components and Projects
that block deletion.

### Checks on a stand

- Flux on the management cluster serves `source.toolkit.fluxcd.io/v1`
  GitRepositories and `kustomize.toolkit.fluxcd.io/v1` Kustomizations, and
  kustomize-controller handles objects without a sharding label;
  `deletionPolicy: Orphan` needs kustomize-controller 1.5 or newer.
- The first revision applies, and the Kustomization reports Ready with the
  revision that `GitOpsReady` shows.
- A ReleaseBinding of a prod environment pushed to the repository fails the
  Kustomization with the change request message and creates nothing.
- A SecretReference from the repository, whose value was written after
  `bao login -method=oidc`, becomes a Secret in the dev data plane, and the
  workload sees the value.
- Removing `spec.gitops` leaves the applied objects in place.
- A Project pushed without a ProjectReleaseBinding gets
  `ProjectReleaseBinding <project>-<env>` for the first environment within a
  minute, its `dp-...` namespace appears, and the component bound by
  `autoDeploy` becomes Ready.

## Production

Production bindings are written only by the change controller, after a
ChangeRequest is approved. The organization repository declares the
production state it wants in `production/`, and a merged merge request (GitLab)
or pull request (GitHub) that changes it becomes a ChangeRequest: the author
is the requester, and the merge request review is the approval. The change
controller executes it exactly like a change from the portal, and portal and
ITSM decisions keep working on it.

### Declared state

Every YAML file below `production/` holds one or more `ProductionRelease`
documents, one per binding:

```yaml
apiVersion: aep.aenix.io/v1alpha1
kind: ProductionRelease
metadata:
  name: checkout
spec:
  target: {kind: Component, project: payments, name: checkout, environment: prod}
  releaseName: checkout-7f9c2d1
---
apiVersion: aep.aenix.io/v1alpha1
kind: ProductionRelease
metadata:
  name: orders-db
spec:
  target: {kind: Resource, project: payments, name: orders-db, environment: prod}
  releaseName: orders-db-5b8e0a4
  parameters: {resourcesPreset: t1.medium, size: 20Gi}
  retainPolicy: Retain
```

| Field | Meaning |
|---|---|
| `target` | The binding, as in a ChangeRequest: `kind` Component, Resource or Project, `project` (not for Project), `name`, `environment`, which must be an environment of the Organization with a tier other than `nonprod`. |
| `releaseName` | The release to pin: ComponentRelease, ProjectRelease or ResourceRelease. Required unless `state` is Absent. |
| `parameters`, `retainPolicy` | Resource only: `resourceTypeEnvironmentConfigs` and the retain policy of the binding. |
| `state` | `Present` (default) or `Absent`, which decommissions a Component or Resource binding; `deleteData: true` also deletes a resource's data and needs the normal model. |
| `model` | `normal` (default), `standard` or `emergency`, with the approval rules of the change service. |
| `window` | Optional `start` and `end` (RFC 3339) of the change window. |

The JSON Schema is
[`internal/changegitops/productionrelease.schema.json`](../internal/changegitops/productionrelease.schema.json);
point your editor or CI at it. Unknown fields are rejected. `go test
./examples/...` plans the example the way the change service does.

Flux never applies this directory: the operator sets the GitRepository's
`spec.ignore` to Flux's default exclusions plus `/production/`, so the
directory is not in the artifact even when the repository has no
`kustomization.yaml`. Keep `production/` at the repository root.

### From merge request to change

1. The VCS calls the change service's webhook when a merge request is
   merged; a scan every five minutes catches missed calls. The service
   reads everything else from the VCS API with the organization's read
   credential, never from the payload.
2. Only merge requests into the repository's branch (`spec.gitops.branch`)
   merged within the lookback (72 hours by default) count. Of the files
   under `production/` the merge request changed, the service compares each
   entry at the merge base and at the reviewed head; an entry that differs
   is planned. Its desired state is taken from the merge commit and must
   equal the reviewed head, otherwise the entry is skipped. An invalid file
   rejects the whole merge request.
3. A changed Component or Project entry becomes a `promote`; a Resource entry
   that did not exist becomes a `promote` that creates the binding (its
   parameters apply with the next merge request that changes the entry), an
   existing one a `resource-update` with its full declared state; `state:
   Absent` becomes a `decommission`. Removing an entry from the file does
   nothing.
4. The ChangeRequest is named after the organization, merge commit and
   binding, so a replayed webhook or the scan finds it again instead of
   creating another. It carries `spec.source: {kind: VCS, provider, url,
   commit}` with the merge request URL and merge commit, and the merge
   request title and URL as justification.
5. If any change was requested for the same binding after the merge, through
   any path, the merge is not applied: an old merge never overrides newer
   intent.

### Requester and approvals

The merge request author must map to exactly one identity provider user who
may request changes of the organization (`aep-<org>-developer`, `-platform`
or `-admin`), otherwise nothing is created. The author's groups are recorded
as `requesterGroups`.

Approvals count only when they cover the merged head: on GitHub the latest
APPROVED, CHANGES_REQUESTED or DISMISSED review of each user decides and
must be APPROVED on the head commit. GitLab records no commit per approval,
so an approval counts when it was given while the merged head was the head of
the merge request. GitLab writes a merge request version shortly after the push
it records, which makes the version's time an upper bound of the push: an
approval counts when it was given after the version that introduced the merged
head, and any approval counts when the merged head is the first head of the
merge request, since there is no older head it could have been given for. An
approval given in the moment between a later push and its version does not
count, because it may belong to the previous head; such an approver approves
again. Nothing counts when the latest version is not the merged head. Each
approver is mapped like the author and then judged by the rules of the
decision API: never the requester, never a service account, only a group
eligible for the change (`aep-<org>-approver` for application changes,
`aep-security-oncall` for emergency changes), one decision per user. Users
who do not map or map ambiguously are ignored. Eligible approvals are
recorded in `status.approvals` with `source: vcs` and the merge request URL as
evidence, and the controller evaluates them like any other decision. Without
enough of them the change stays Pending, and an approver completes it in the
portal or through ITSM; nothing is escalated.

Users are mapped by `gitops.identityMapping` of the `aep-change` chart:

- `username` (default): the VCS username equals the Keycloak username. Use it
  when GitLab or GitHub Enterprise signs users in through the same Keycloak.
- `email`: the account's public email equals the verified email of exactly
  one Keycloak user. GitLab and GitHub accept a public email only from the
  account's verified addresses; an account without one is not mapped.

The lookup uses the confidential Keycloak client `aep-change-gitops`, whose
service account needs the `realm-management` roles `view-users` and
`query-groups`. Groups come from the user's direct group memberships, the
same groups the token's groups claim carries.

### Trust

A VCS source is a claim that a reviewed merge request requested the change,
so only the source's own identity may make it. The `aep-change` chart renders
the ValidatingAdmissionPolicy `<namespace>-<release>-vcs-source`, with or
without the source, which denies:

- creating a ChangeRequest with a VCS source by any identity except
  `system:serviceaccount:<namespace>:<release>-gitops`;
- adding, changing or removing an approval with `source: vcs` by any other
  identity, including the change API, the controller and administrators;
- an approval with `source: vcs` on a ChangeRequest without a VCS source;
- the source creating other ChangeRequests, recording other decisions or
  changing the phase.

The controller also ignores a `vcs` approval on a change without a VCS
source. The spec stays immutable and the change service's validation is
unchanged, so a VCS change is checked exactly like a portal change.

Protect the branch, require approvals, and keep the author's own approval
from counting in the repository as well: the change service enforces its own
rules, but the review is only as good as the repository's settings.

### Feedback

With a token in the Secret `aep-gitops-feedback` (key `token`) in
`tenant-<org>`, the source posts commit statuses on the merge commit: one per
binding (`aep/production/<kind>/<project>/<name>/<environment>`) naming the
ChangeRequest and whether the merge request approved it, the final phase once
the change is Applied, Failed, Rejected, Expired or Superseded, and one
status `aep/production` when the merge request yields no change and why. The
token needs commit status write access (GitLab `api` scope with the Developer
role; GitHub `repo:status` or the App permission `statuses: write`). Without
the Secret nothing is written to the VCS, and the ChangeRequest and the
source's log are the only record.

### Drift

Git is not reconciled against production. If a binding changes later through
the portal or ITSM, the file stays as it was, and the next merge request that
changes the entry is planned against the live binding: the controller
snapshots it before approval and fails the change as Stale if it changes
before the apply. An entry that no merge request touches keeps whatever
production runs.

### Setup

1. Create the Keycloak client `aep-change-gitops` (confidential, service
   accounts only, roles above) and store its secret in the release
   namespace of `aep-change` under the key `client-secret`.
2. Install `aep-change` with `gitops.enabled=true`, `gitops.keycloak.url`,
   `gitops.keycloak.realm` and `gitops.keycloak.clientSecret`; with
   `ingress.enabled` the webhook route is `https://<host>/v1/vcs-events/<org>`.
3. Set the operator values `componentAccess.change.gitops=true` and
   `componentAccess.change.gitopsWebhookURL=https://<host>/v1/vcs-events`.
   The operator binds the source's rights in `tenant-<org>`, writes the read
   credential `aep-gitops-vcs` and the webhook secret `aep-gitops-webhook`
   there, and registers the merge request hook (see
   [vcs.md](vcs.md#production-merge-requests)).
4. Optionally create `aep-gitops-feedback` for commit statuses.

### Checks on a stand

- A merge request that changes `production/` and is approved by a member of
  `aep-<org>-approver` creates an Approved ChangeRequest with `spec.source`,
  and the controller applies it.
- The same merge request approved only by its author or by a developer
  creates a Pending change, which a portal decision completes.
- Replaying the webhook delivery from the VCS creates nothing new; a delivery
  with a wrong secret returns 401.
- `kubectl create` of a ChangeRequest with `spec.source.kind: VCS` as an
  administrator is denied by `<namespace>-<release>-vcs-source`.

## Bootstrap on a Cozystack management cluster

Cozystack already runs Flux. The platform repository needs its
source-controller, kustomize-controller and helm-controller; check that all
three are running, for example with
`kubectl get deploy -A | grep -E '(source|kustomize|helm)-controller'`.

1. Create the repository from `examples/gitops/platform`, set the Git URL in
   `bootstrap/gitrepository.yaml`, the versions in
   `clusters/management/settings.yaml` and your domains in the HelmReleases
   and custom resources. Fill in and encrypt the Secrets.
2. Prepare what stays manual (see below): DNS, the IdP realm and clients, the
   fleet chart PVC.
3. Create the namespace, the Git credentials and the SOPS key:

   ```sh
   kubectl create namespace aep-gitops
   kubectl -n aep-gitops create secret generic aep-platform-git \
     --from-literal=username=git --from-literal=password="$GIT_READ_TOKEN"
   kubectl -n aep-gitops create secret generic sops-age \
     --from-file=age.agekey=aep.agekey
   ```

4. Apply the bootstrap directory from a checkout of the repository:

   ```sh
   kubectl apply -k bootstrap/
   ```

   With the Flux CLI the same objects can be created as

   ```sh
   flux create source git aep-platform -n aep-gitops \
     --url=https://git.example.org/platform/aep-platform.git --branch=main \
     --secret-ref=aep-platform-git
   flux create kustomization aep-platform -n aep-gitops \
     --source=GitRepository/aep-platform --path=./clusters/management --prune=true
   ```

5. Follow the reconciliation:

   ```sh
   flux get kustomizations -n aep-gitops --watch
   flux get helmreleases -n aep-gitops
   kubectl get controlplanes,organizations
   kubectl get externalclusters -A
   ```

If releases installed by hand already exist under the same names and
namespaces, Flux upgrades them in place; verify the takeover on a stand first.

## Upgrades

An upgrade is a merge request. Take the chart versions from the release's
`release/manifest.yaml`, set them in the HelmReleases, set `AEP_VERSION` to the
release build version and, for an air gap, mirror the release before merging.
The operator and change HelmReleases install and replace their CRDs on upgrade
(`crds: CreateReplace`), so the manual CRD step of [install.md](install.md)
does not apply to them. Rolling back is reverting the merge.

## What stays manual

- The Git deploy credentials and the SOPS private key, which Flux needs
  before it can read anything else.
- DNS, the IdP realm, its federation and the clients the operator does not
  manage, including the portal and CLI clients (see
  [known gaps](known-gaps.md)).
- Staging the fleet charts into the PVC named by `fleet.chartsPVC`
  ([fleet.md](fleet.md#delivery-and-network)) and joining each external
  cluster with `aep-fleet join`, which runs against the target cluster.
- The OCM hub installation ([fleet.md](fleet.md#hub-installation-profile-not-deployed-by-aep))
  and, with ESO, the store and its `ClusterSecretStore`.
- Deleting Organizations and ControlPlanes, which needs a maintenance window.
- The Keycloak client of the change service's GitOps source and its optional
  commit status token (see [production](#production)).

## SRE agents

Declare `spec.sreAgent` on the Organization and supply its LLM/database Secret
in `aep-<org>` using SOPS or External Secrets. Configure the platform operator's
`sreAgent.chart`, endpoint and JWT values as described in
[SRE agent](operator.md#sre-agent). Do not also reconcile a manual HelmRelease
for the same agent: the operator owns `sre-agent` in `aep-<org>` and its MCP
NetworkPolicy. The static MCP `organizations` list is only needed for agents
outside operator management. The reference platform example does not install
an SRE agent; add the spec and runtime Secret when enabling one.
