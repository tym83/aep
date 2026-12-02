# Platform repository (GitOps)

The platform repository lets a Git repository, read by Flux on the Cozystack
management cluster, run AEP: the operator and its components, ControlPlanes,
Organizations, RateCards, external cluster assignments and the ITSM bridges are
objects in Git, and a merge into the protected branch is how they change. The
portal and the change service keep working beside it; they write the same
objects through their own approval paths.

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
itsm/                      one ITSM bridge HelmRelease per organization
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
| `aep-itsm` | organizations | waits for the releases |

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
credentials. The repository holds them in one of two ways; neither puts a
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
`keycloak.manageClients` it creates the per-organization change, Argo CD and
publisher client credentials (see [operator.md](operator.md#keycloak-clients)).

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
  manage, including the portal, CLI and ITSM (`aep-itsm-<org>`) clients (see
  [known gaps](known-gaps.md)).
- Staging the fleet charts into the PVC named by `fleet.chartsPVC`
  ([fleet.md](fleet.md#delivery-and-network)) and joining each external
  cluster with `aep-fleet join`, which runs against the target cluster.
- The OCM hub installation ([fleet.md](fleet.md#hub-installation-profile-not-deployed-by-aep))
  and, with ESO, the store and its `ClusterSecretStore`.
- Deleting Organizations and ControlPlanes, which needs a maintenance window.
