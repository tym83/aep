# Compliance scanning

AEP reports three kinds of compliance evidence for every application cluster
tier of an Organization:

- policy results of the Kyverno bundles (see [policies](policies.md));
- image vulnerabilities and workload configuration checks from
  [trivy-operator](https://github.com/aquasecurity/trivy-operator);
- the CIS Kubernetes Benchmark for worker nodes from
  [kube-bench](https://github.com/aquasecurity/kube-bench).

Scanning is opt-in per tier. The operator installs and configures the
scanners, normalizes their results into bounded snapshots on the management
cluster, and the read API and portal show those snapshots. Neither the read
API nor the portal contacts tier clusters.

Approved `policy-exception` changes turn into scoped Kyverno PolicyExceptions
with a deadline. They are described at the end of this document.

## Configuration

```yaml
apiVersion: aep.aenix.io/v1alpha1
kind: Organization
metadata:
  name: acme
spec:
  compliance:
    tiers:
      - tier: nonprod
        trivy:
          enabled: true
          schedule: 24h            # rescan interval, 1h..168h, default 24h
          severities: [CRITICAL, HIGH, MEDIUM]   # default
          concurrentScans: 2       # 1..10, default 2
          resources:               # scan job resources, optional
            limits: {cpu: 500m, memory: 512Mi}
          dbRepository: registry.example.com/aep/trivy-db        # optional
          javaDBRepository: registry.example.com/aep/trivy-java-db
        cis:
          enabled: true
          benchmark: cis-2.0       # default, Kubernetes 1.34-1.35
          schedule: 24h            # run interval, 1h..720h, default 24h
      - tier: prod
        cis:
          enabled: true
```

A tier must exist in the Organization profile (`prod` does not exist in the
`small` profile). Validation errors set `ComplianceScanningReady=False` with
reason `InvalidSpec`. The condition never blocks other provisioning steps:
scanning is reported separately and does not delay `Ready`.

Removing a tier entry or setting `enabled: false` uninstalls the scanner of
that tier. Stored results then show the scanner as `NotConfigured`; old
findings are deleted.

## What the operator installs

### Trivy

For each tier with `trivy.enabled`, the operator creates a Flux
OCIRepository and remote HelmRelease `aep-trivy-operator` in
`tenant-<org>-<tier>` that installs trivy-operator chart 0.32.1 into the
tier namespace `aep-scanning`. The release depends on
`aep-app-cluster-baseline`, so the admission policies are in place first.
The chart, the operator image and the Trivy image are pinned by digest in the
release inventory (`release/manifest.yaml`) and pulled through the
installation mirror like every other delivered chart.

Only two scanners are enabled:

- the vulnerability scanner, which writes `VulnerabilityReport` objects for
  the images of each workload;
- the configuration audit, which writes `ConfigAuditReport` objects.

RBAC assessment, infrastructure assessment, cluster compliance, the exposed
secret scanner, SBOM generation and the node collector stay disabled. As a
result no Trivy pod needs host access and no report can contain secret
contents. Scan jobs and the operator run as non-root with the
`RuntimeDefault` seccomp profile and resource limits, so they satisfy the
restricted Pod Security rules of the bundles without any exception.
`aep-scanning` itself is excluded from scanning.

Reports are rescanned after `schedule` (trivy-operator report TTL).

### kube-bench

The operator runs CIS benchmarks itself rather than through a CronJob. When a
run is due, it creates one Job per worker node in `aep-scanning` of the tier,
pinned to the node with `nodeName`. Control-plane nodes are skipped. Each Job
runs `kube-bench run --targets node --benchmark <benchmark> --json` and is
labelled `aep.aenix.io/scanner: kube-bench`. On the next maintenance pass the
operator reads the Job logs, normalizes the JSON, stores the run and deletes
the Jobs. A Job that does not finish within 15 minutes marks its node as
failed in the run.

kube-bench must read kubelet configuration and files on the node, so its pods
need `hostPID` and read-only host mounts. The bundles do not grant this with a
namespace-wide bypass. Instead:

- the `no-host-access` rule of the baseline and the restricted rule of the
  nonprod bundle exclude only pods labelled `aep.aenix.io/scanner: kube-bench`
  in `aep-scanning`;
- the native ValidatingAdmissionPolicy `aep-scanner-workloads` allows such
  Jobs to be created only by the tier operator identity
  (`system:serviceaccount:aep-system:aep-operator`), such pods only by the Job
  controller with a Job owner, and only the host paths listed in the baseline
  values (`scanner.hostPaths`), mounted read-only, without privileged mode,
  privilege escalation, host network, host IPC, init or ephemeral containers.
  CronJobs with the label are refused.

A user who can create pods in `aep-scanning` therefore still cannot obtain
host access by copying the label.

### Hosted control plane

AEP tier clusters are Kamaji tenant clusters. Their API server, controller
manager, scheduler and etcd run as pods in the management cluster, so their
processes and files are outside the tier nodes. Benchmark sections 1
(control plane components), 2 (etcd) and 3 (control plane configuration) are
reported as `not-assessed` with that reason instead of pass or fail. Section 5
(policies) is also `not-assessed` in kube-bench results: these controls are
manual in the benchmark and are covered by Kyverno policy results and the Trivy
configuration audit. Section 4 (worker nodes) is assessed on every worker.

## Stored results

A leader-elected maintenance loop in the operator collects results every five
minutes (immediately after a configuration change or while a CIS run is
active) and writes ConfigMaps into the operator namespace, labelled with the
Organization UID. Deleting the Organization deletes them.

| ConfigMap | Key | Content |
|---|---|---|
| `compliance-scan-<org>-<tier>` | `summary.json` | schema version, collection time, Trivy state, scanner version, database source, oldest and newest report time, coverage, counts by severity, CIS state, coverage, totals, the active run and the last five runs, current policy exceptions |
| `compliance-findings-<org>-<tier>-<n>` | `findings.json` | up to 400 findings per page, at most 2000 per tier, most severe first |
| `compliance-run-<org>-<id>` | `run.json` | one CIS run: benchmark, kube-bench version, per-node state, per-section pass/fail/warn/not-assessed with reasons, controls with remediation |

A vulnerability finding contains the CVE, severity, namespace, workload,
container, image and digest, package, installed and fixed version. Coverage
compares workloads that have a configuration audit report with those that
also have a vulnerability report; a CIS coverage compares worker nodes with
nodes that returned results.

trivy-operator reports do not carry the vulnerability database version.
Database freshness is therefore expressed by report times and the configured
database source.

## Read API and portal

`GET /v1/organizations/{org}/compliance` returns the scan summary next to the
policy snapshot for each tier, `GET .../compliance/findings` pages through
findings with filters, and `GET .../compliance/runs/{id}` returns one CIS run.
See [portal API](portal-api.md). A missing summary, or one not refreshed for
12 minutes, is reported as stale; the portal then shows the results as
unknown, never as clean.

The portal page `/aep/compliance` has four tabs: Policies (Kyverno results),
CIS (runs, coverage, sections that were not assessed and why), Vulnerabilities
and Configuration (counts, coverage, scanner and database freshness, filtered
findings).

## Air gap

The trivy-operator chart, its image, the Trivy image and the kube-bench image
are part of the release inventory and are mirrored with the rest of the
release. The vulnerability database changes daily and is not part of an
immutable release. In an air-gapped installation mirror it on a schedule, see
[air gap](airgap.md#trivy-vulnerability-database). With
`--image-registry-mirror` set, the operator points Trivy at
`<mirror>/mirror.gcr.io/aquasec/trivy-db` and `trivy-java-db` and enables
offline scanning; `dbRepository` and `javaDBRepository` override this.

## Policy exceptions

A `policy-exception` ChangeRequest asks to exempt a few workloads from named
rules of one policy until a deadline:

```json
{
  "operation": "policy-exception",
  "model": "normal",
  "organization": "acme",
  "target": {"kind": "Organization", "name": "acme"},
  "desired": {
    "tier": "nonprod",
    "policy": "aep-restricted",
    "rules": ["restricted"],
    "namespace": "shop",
    "kinds": ["Deployment", "Pod"],
    "names": ["legacy-agent", "legacy-agent-*"],
    "owner": "alice@example.com",
    "expires": "2026-12-10T12:00:00Z"
  }
}
```

The change service rejects broad requests at submission:

- the `standard` model, because an exception always needs a human approver;
- more than five rules or ten names, an empty owner, and unknown fields;
- wildcards, except a `-*` suffix on a name prefix of at least three
  characters, which matches the generated Pod names of one workload;
- platform namespaces (`kube-system`, `kyverno`, `aep-system`, `aep-scanning`,
  `cozy-*` and others);
- kinds other than Pod and its controllers;
- a deadline in the past or more than 30 days ahead.

After approval the change enters `Applying` and waits. The change controller
has no tier credentials. The operator maintenance loop finds approved,
validated changes for each tier and creates the Kyverno PolicyException
`aep-system/aep-chg-<hash>` with a short-lived token of the tier
ServiceAccount `policy-exception-manager`, the only identity the admission
guard allows to write exceptions. The exception carries the annotations
`aep.aenix.io/change-request: <org>/<change>` and `aep.aenix.io/expires`, and
matches only the requested namespace, kinds and names; rule names include
Kyverno's autogenerated controller variants. The operator then records the
annotation `aep.aenix.io/policy-exception` on the ChangeRequest, which moves
it to `Applied`, and emits the event `PolicyExceptionCreated`.

When the deadline passes, the existing maintenance pass deletes the exception
and emits `PolicyExceptionExpired` on the ChangeRequest. Both actions are also
logged by the operator. Current exceptions with their change, policy and
deadline appear in the scan summary.
