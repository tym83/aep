# Installation and upgrades without Internet access

AEP mirrors OCI charts and container images using one registry prefix. For example,
`ghcr.io/tym83/aep-bridge` becomes
`registry.example.com/aep/ghcr.io/tym83/aep-bridge`. Upstream hostnames remain path
components to avoid collisions. A source port is encoded as `_`, and Docker Hub
short names are expanded to `docker.io/library/...` or `docker.io/...`.

## Scope and prerequisites

The inventory covers the charts in `charts/` and `policies/`, their rendered
containers (including hooks and init containers), the operator's pinned Kyverno,
kgateway, Argo CD, OpenChoreo data-plane and Strimzi charts, and standalone/controller-created
images in `release/extra-images.yaml`. It also pins the control plane charts:
`oci://cr.openchoreo.dev/openchoreo/helm-charts/openchoreo-control-plane` 1.4.0-m.3
with the `cr.openchoreo.dev/openchoreo/{controller,openchoreo-api,cluster-gateway,event-forwarder}:v1.4.0-m.3`
images, the authorization bootstrap hook image `registry.k8s.io/kubectl:v1.36.0` and
`ghcr.io/tym83/aep-portal` in place of the OpenChoreo UI, and
`oci://ghcr.io/external-secrets/charts/external-secrets` 2.0.1 with
`ghcr.io/external-secrets/external-secrets:v2.0.1`. The external-secrets artifact
carries layers besides the chart, so its Flux source selects the Helm chart layer.
Thunder is not part of the inventory; the control plane OpenBao is a Cozystack
application whose images come with Cozystack. Both production and nonproduction policy
bundles are included. ServiceClaim CRDs and bootstrap RBAC are embedded in the
operator; they do not require a GitHub download. The optional LLM and SRE charts
(including token-proxy), audit-forwarder, control-plane backup and ITSM bridge
are included, but model weights must be staged separately on their PVC.

A `ControlPlane` resource installs the OpenChoreo control plane and its content
charts from the mirror; External Secrets is installed from the mirror in every tier cluster.
Set a fixed `spec.clusterGateway.host`: the default `nip.io` gateway host needs
public DNS. The operator resolves the fixed host inside tier clusters; external
fleet clusters need a corporate DNS record ([operator.md](operator.md#gateway-host-in-air-gaps)).
Argo Workflows and the OpenChoreo observability
plane are not covered; inventory and mirror them separately if your installation
uses them.
Cozystack, Kubernetes, cert-manager, CNI, storage and Flux are prerequisites, not
AEP artifacts: follow [Cozystack's air-gap guide](https://cozystack.io/docs/install/kubernetes/air-gapped/) for
its air-gap installation and registry configuration for your pinned version.
Build-time dependencies in Dockerfiles (Node, apt, Yarn, Go modules and base
images) are not runtime artifacts. Build and publish AEP images on the connected
build network; disconnected rebuilding is a separate workflow.

Use a registry supporting OCI manifests, Helm media types and multi-platform
indexes. Configure nodes/container runtimes to trust its CA and authenticate
pulls in **every** management, control-plane and tier cluster. Flux credentials
alone do not authenticate kubelet image pulls. Prepare the chart source Secrets
in aep-system; the operator copies the configured Secrets into each managed
tenant namespace before creating OCIRepository objects. `secretRef` is a Docker registry credentials Secret; `certSecretRef`
contains the CA (and client certificate/key if mTLS is required) in the format
supported by your installed Flux source-controller.

## Prepare an immutable release

Run from the repository root on a connected machine with Go and Helm 3 installed:

```sh
go build -o bin/aep-release ./cmd/aep-release
# Regenerate upstream pins only when the artifact set changes.
bin/aep-release manifest
# After publishing all images for this release:
bin/aep-release manifest --build-version v1.2.3
# Populate release/.cache with the pinned upstream charts as in ci.yml.
bin/aep-release manifest --check
```

Repository-built charts and images are inventoried before CI publishes their
signatures. Generation records their local chart digests or reviewed image pins
with `signature: required-at-publish`, without querying remote signatures. New
image tags still require digest resolution. Exact image names come from the
repository's image build matrix; upstream signature discovery is unchanged.
`mirror` and `bundle` resolve this marker to the published signature digest and
fail if it is absent. With a key, they verify that signature normally. Bundles
record the resolved signature digest so `load` verifies it offline with the
operator's trusted key. The marker never exempts an artifact from verification.

Generation resolves real digests; any missing image/chart or signature discovery
error fails generation. It renders upstream charts by digest using the operator's
values, and local charts with representative required identity values. It packages
local charts and the Argo CD HTTP chart deterministically into `release/artifacts/` (an OCI layout), so new
chart changes never reuse a previously published chart's digest. Commit this
layout alongside `release/manifest.yaml`; keep it with the CLI when mirroring.
Run commands from the repository root. `--root` changes inventory input paths;
manifest and local layout paths resolve relative to --root. Bundle and extraction
paths are explicit CLI paths relative to the working directory.

AEP-owned images are explicitly marked `own: true` in the source inventory,
with repository and `version: "@build"`, without a stale tag or digest. Ownership
is an exact repository allowlist, not the `aep-*` prefix. Upstream images always
retain their reviewed version and digest.

`images.yml` injects `internal/version.Version` through `AEP_VERSION` and Go
`-ldflags -X`: main builds use `sha-<full commit>`, and `v*` builds use the exact
Git tag, including `v`. Commit tags let main deploy its matching bridge without
waiting for an unrelated inventory update. The operator accepts an own image tag
only when it matches its build version; an explicit `repo:tag@digest` flag is an
intentional immutable override. Digest-only own references and unknown repositories
are rejected. If the embedded inventory pins that version, its digest is appended;
a conflicting explicit digest is rejected. Upstream inventory checks are unchanged.

Chart own-image defaults use `global.aepVersion`, falling back to `.Chart.AppVersion`.
Set that global value to the operator build version for source-chart installs.
`image.tag` overrides it; `image.digest` is optional. Release pins are stored in
`global.aepDigests` by repository and apply only to the matching global version, so
a different explicit tag does not silently inherit the release digest. The change
chart shares `image.tag` between API/controller, with optional component digests;
the SRE chart uses `tokenProxy.image` for its own sidecar. Upstream images keep
mandatory digests. Full-string image overrides remain supported by charts that
previously accepted them.

After all `v*` images are published, the release job runs
`manifest --build-version "$GITHUB_REF_NAME"`: it resolves own digests, writes
chart values and AppVersion, assigns release chart versions, and rebuilds the local
OCI packages. It publishes and signs those charts when a signing key is configured, then records
the published signatures with `manifest --refresh-local --discover-signatures`.
It uploads the manifest, layouts and
values as a workflow artifact. The source inventory remains build-independent.
Main chart publication waits for the image build and uses commit tags with unique
`0.0.0-sha-<commit>` chart versions. The operator image is built before digest
resolution; release chart flags provide the frozen bridge reference, avoiding a
self-referential operator digest.

Charts the operator itself delivers (`aep-component-types`, `aep-builds`) carry
the Chart.yaml annotation `aep.aenix.io/fixed-version: "true"`. Builds leave their
version and values unchanged, so the operator's embedded inventory pins their
digest. `charts/fixed-versions.yaml` records the digest of each published
version; a test fails when chart content changes without a version bump, a new
entry there and the matching operator constant. Bump to a version not yet present
in the chart registry: publishing refuses to retag an existing version.

`manifest --check` is offline: it checks rendered images, local OCI bytes and a
fingerprint of tracked `charts/`, `policies/`, `release/`, root Dockerfiles,
`portal/Dockerfile`, and `.github/workflows/images.yml`. The explicit Go inputs for
upstream chart/image values are `internal/operator/argocd.go`, `delivery.go`,
`policies.go`, `mirror.go` and `controlplane_values.go`. Tests, the generated manifest/layout and
`release/.cache` are excluded. Ordinary Go implementation edits do not require
network re-resolution. After local chart changes, use `manifest --refresh-local`
to rebuild chart layouts while preserving upstream pins; use full generation when
the upstream artifact set changes. Keep the resulting layout beside the manifest.

For main air-gap transfers, either first freeze inventory with
`manifest --build-version sha-<commit>`, or pass `--build-version sha-<commit>` to
`mirror`/`bundle`. Unresolved placeholders require an explicit version. Resolution
and signature discovery happen on the connected machine, before copying; bundles
contain resolved digests and loading them does not resolve tags. Existing mirror
tags cannot be replaced accidentally; `--allow-retag` is an explicit override.

Argo CD 9.7.1 is fetched from `https://argoproj.github.io/argo-helm` and
packaged as `oci://argoproj.github.io/argo-helm/argo-cd` in the local layout.
This is a logical mirror path, not an upstream OCI registry. `mirror` and
`bundle` read its bytes from the layout; the mirrored operator selects those
same bytes by digest. Argo CD and Redis images use the image mirror, including
the Redis initialization hook. With no chart mirror, `--argocd-chart-url`
continues to select an HTTP Helm repository and the pinned chart version.
With a chart mirror, the packaged OCI chart takes precedence over HTTP URLs;
an OCI override must identify the inventory chart (optionally already mirrored).

Credentials use the standard Docker credential keychain (`docker login` and
credential helpers). Use `--ca /path/to/registry-ca.pem` for a private registry CA.
`--insecure-registry=registry.example.com:5000` enables HTTP for that host only; it does not disable HTTPS certificate verification.

```sh
bin/aep-release mirror --to registry.example.com/aep --ca registry-ca.pem --key vendor.pub
```

Copying retains all index children, original manifest bytes, digests and version
tags. Repeating a copy skips matching destination manifests and reuses blobs;
an existing tag with different content fails unless --allow-retag is explicitly set.
A rerun checks the destination before reading the source, so artifacts already
copied cost no pulls against public registry rate limits.

`--skip <ref>` (repeatable, also for `bundle`) leaves out an artifact the
installation does not use, such as `index.docker.io/vllm/vllm-openai` when no
organization runs `aep-llm`. Skipped artifacts are printed; a ref that matches
nothing fails. Components that need a skipped image cannot start offline.

`--jobs 1` uploads one blob at a time, for registries whose storage backend
cannot absorb parallel multi-gigabyte writes.

The vendor public key for releases of this repository is
[`release/vendor-cosign.pub`](../release/vendor-cosign.pub). Release workflows
sign own images and chart digests with the matching private key; obtain the
key through a channel you trust before passing it as `--key` or `--trust-key`.

## Trivy vulnerability database

Compliance scanning (see [compliance](compliance.md)) needs the Trivy
vulnerability database, which is published daily as OCI artifacts and is not
part of an immutable release. Copy it into the mirror on a schedule, for example
daily, from a connected host:

```sh
oras copy mirror.gcr.io/aquasec/trivy-db:2 MIRROR/mirror.gcr.io/aquasec/trivy-db:2
oras copy mirror.gcr.io/aquasec/trivy-java-db:1 MIRROR/mirror.gcr.io/aquasec/trivy-java-db:1
```

`crane copy` works the same way. In a fully disconnected installation transfer
the artifacts with `oras pull` and `oras push` through the same media as the
release. With `--image-registry-mirror` set, the operator configures Trivy to
use these repositories and to scan offline; per-tier `dbRepository` and
`javaDBRepository` override them. If the database is not refreshed, scans keep
working against the old database, and the portal shows report times so that the
age of the results stays visible.

## Fully disconnected transfer

On the connected machine:

```sh
bin/aep-release bundle --out release/transfer --key vendor.pub
```

Transfer the complete directory and the binary through your approved process.
On the isolated side:

```sh
./aep-release load --from transfer --to registry.example.com/aep \
  --ca registry-ca.pem --key vendor.pub
```

The directory contains `layout.tar`, `manifest.yaml` and `checksums.json`. Loading
verifies both file checksums before extraction or registry writes, rejects unsafe
archive paths and links, and verifies recorded signatures before copying. The
loader needs only the directory and destination registry; it never contacts an
upstream registry. Preserve the manifest and checksums through a trusted channel:
checksums detect corruption, but do not authenticate a release inventory.

Cosign simple-signing artifacts at the conventional `sha256-<digest>.sig` tag are
discovered and pinned during generation, copied with their subjects, and verified
against the independently supplied PEM public key (ECDSA, RSA or Ed25519).
With --key, every artifact must have a valid signature, including artifacts whose
signature field is missing. Checksums supplied inside the bundle never establish
trust. Use repeated --trust-key=registry/prefix=vendor.pub for per-prefix trust
and --verify=registry/prefix,other/prefix to require verification explicitly.
Prefix boundaries are respected; the most specific trusted key wins. Unknown
or keyless signatures are copied without verification when their artifact is
not required by policy; required artifacts fail closed without a trusted key.
Keyless verification and OCI-referrer-only discovery are unavailable offline.

Load extracts into the system temporary directory by default. --work-dir selects
a writable parent (the bundle can be read-only); --max-size caps total extracted
bytes, defaulting to 100 GiB. Archive links and path traversal are rejected.

## Install

Follow [install.md](install.md), using your release's chart versions and images.
Use the same registry prefix for every AEP chart:

```yaml
global:
  imageRegistry: registry.example.com/aep
  # Every AEP chart: pods pull from an authenticated mirror with this Secret.
  imagePullSecrets: [{name: mirror-auth}]
registrySecret: mirror-auth
registryCASecret: mirror-ca
```

The last two values belong to the operator chart. They configure Flux
`OCIRepository.spec.secretRef` and `.certSecretRef`. Create the referenced Secrets
in aep-system before onboarding an organization. They are copied with organization ownership checks. The operator flags
are `--image-registry-mirror`, `--chart-registry-mirror`, `--registry-secret` and
`--registry-ca-secret`; both mirror flags normally use the same prefix. For an HTTP chart mirror, set
registryInsecure: true (operator --registry-insecure).

When `registrySecret` is a `kubernetes.io/dockerconfigjson` Secret and an image
mirror is set, it also authenticates image pulls in tier clusters. The operator
copies it as `aep-mirror-pull` into `openchoreo-data-plane`, `kyverno`,
`argocd` and `aep-kafka` before the charts start (the bootstrap contract creates those
namespaces and a Role limited to that Secret), sets each delivered chart's
`imagePullSecrets`, and the baseline bundle adds it to pods created at runtime
there. kgateway's Envoy proxies get it from GatewayClass parameters instead
(GatewayParameters `openchoreo-data-plane/aep-mirror-pull`), because on a fresh
tier they start before Kyverno and the baseline policy. Strimzi passes the chart's
pull secret to the Kafka brokers and entity operators it creates. Its broker
image `quay.io/strimzi/kafka:0.50.0-kafka-4.1.1` is selected through operator
environment variables, so it is listed in `release/extra-images.yaml`. Cozystack's own addons pull from the
registry configured for Cozystack, not from this mirror.

```sh
helm upgrade --install aep-operator \
  oci://registry.example.com/aep/ghcr.io/tym83/aep/charts/aep-operator \
  --version <release> --namespace aep-system --create-namespace \
  -f operator-values.yaml -f mirror-values.yaml
```

Helm itself needs registry login and CA trust on the administration machine.
Apply `global.imageRegistry` to the change, read, bridge, ledger, SRE and LLM
charts too. Overrides must use the original source references; the helper
preserves their tag or digest and handles already mirrored references idempotently.
Operator delivery configures each upstream chart's actual registry fields,
including Kyverno hooks and kgateway's dynamically created proxy images.

Configure organization policy registry allowlists and production platform image
trust for the **mirrored** names. Copying signatures preserves their signed digest;
it does not make a private mirror a trusted signing authority. Supply your vendor
public keys to production policy values. Private image verification also needs
Kyverno registry credentials and CA trust configured in the target cluster.

## Upgrade and verify

1. Generate the new release manifest on the connected build network after its
   images are published. Compare `git diff OLD..NEW -- release/manifest.yaml`.
   Review added/removed artifacts, chart versions, image digests and signatures.
2. Mirror or bundle/load the new manifest before changing running releases.
   Keep old digests and charts for rollback; the CLI never deletes old artifacts.
3. Upgrade management releases, then verify a canary organization before upgrading
   other organizations. Review CRD changes explicitly as described in install.md.
4. Check Flux source and HelmRelease readiness, image pull events, bridge readiness,
   data-plane agent connectivity and Kyverno policy results. Test both an install
   and an upgrade with public egress denied. These are live acceptance checks;
   the local test suite does not claim a cluster acceptance run.

For automated local verification:

```sh
go build ./... && go vet ./... && go test ./...
bin/aep-release -h
bin/aep-release manifest --check
```

Transfer tests use an in-memory registry, copy multi-platform indexes and Helm
artifacts, repeat operations, load with the original registry stopped, and reject
checksum and signature failures. CI also fetches the pinned upstream charts and
renders their mirrored values, scanning workloads and hooks for public references.

## Troubleshooting

- `MANIFEST_UNKNOWN`: publish the selected image/chart version first. Never insert
  a fabricated digest or substitute a different release silently.
- `manifest is stale`: regenerate after delivery/chart changes and review the diff.
- `x509`: configure trust independently for the CLI, Helm, Flux and node runtimes.
- `401/403`: check CLI keychain credentials, Flux source Secrets, and node pull
  credentials separately. Authorization failures are never treated as absent data.
- `ImagePullBackOff`: compare the full host-preserving repository path and the
  requested tag/digest against the manifest, including kgateway proxy images.
- Signature failure: check the independently distributed vendor key, subject digest
  and copied signature artifact; do not disable production signature policy.
- A controller still contacts an external service: registry mirroring handles
  artifacts, not OIDC, OpenChoreo API endpoints, DNS, model downloads or application
  traffic. Configure those services for the isolated network as well.


## Release signing in CI

Set repository secrets COSIGN_PRIVATE_KEY (cosign private key PEM) and
COSIGN_PASSWORD. Images and exact deterministic chart OCI layouts are signed by
digest with conventional cosign signature tags. Signing steps check that the key
is present, so forks without it can build without signing. Distribute the public
key independently. Do not put private keys into bundles or chart values.
The charts workflow runs aep-release publish-charts; republishing a version with
different content fails and requires a version bump. It never silently skips a
conflicting version or repackages the chart through helm package.
