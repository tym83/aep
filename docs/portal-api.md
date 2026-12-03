# Portal API contracts

The Backstage AEP backend exposes `/api/aep/v1/*`. It requires a Backstage user
credential and `x-openchoreo-token` (the OpenChoreo OIDC access token). It sends
only that user access token upstream as `Authorization: Bearer ...`. It never
uses catalog service credentials for AEP requests, decodes roles without
verification, or writes to Kubernetes or Cozystack directly.

Both upstream services MUST verify signature, issuer, audience and expiry, and
authorize organization membership on every request. The read API must derive
membership and roles from authenticated identity; request paths are not proof
of membership. Decision authorization, separation of duties, protected
environments and operation validation remain enforced by the change API and
OpenChoreo. UI role checks are only presentation.

## Read API

`aep.readApiUrl` is an origin/base path without `/v1`. `cmd/read-api` implements these
endpoints using management-cluster state. It verifies OIDC issuer, signature,
expiry and audience; `--issuer` and `--audience` are required. The portal also
includes a development mock.

### GET /v1/me

```json
{"username":"alice","organizations":[{"name":"acme","roles":["developer","approver"]}]}
```

Return only existing cluster-scoped `aep.aenix.io/v1alpha1` Organizations,
using their DNS-label names. Membership and roles come exclusively from verified
token groups `aep-<org>-<role>` or `/aep-<org>-<role>`, with roles `developer`,
`platform`, `approver`, `admin`, `auditor`, and `finance`. Organizations and roles are sorted
and deduplicated. Unknown roles and missing Organizations are not returned.
Organization routes return 403 for non-members, or 404 for members of an
Organization that no longer exists. The portal
selects the first organization by default and offers a selector for others.
Role `approver` enables the Changes page for that organization.

Finance-only membership permits `/v1/me` and organization costs (200), but
returns 403 on services, changes and compliance. Membership in additional roles
is additive and retains their permissions. Finance has no OpenChoreo role.

### GET /v1/organizations/{org}/services

Return only applications created by the AEP bridge for this organization,
including tenant-environment clusters and managed services. `Postgres` and
`Redis` must have `aep.aenix.io/managed-by=bridge`; `Kubernetes` must be named
`apps` and carry the operator ownership label `aep.aenix.io/organization` equal
to the Organization UID. Only namespaces `tenant-<org>-nonprod` and
`tenant-<org>-prod` are read. Do not enumerate arbitrary Cozystack applications
or return credentials. Row names are `<namespace>/<Kind>/<application-name>`
to avoid collisions across tiers and kinds. Only the AEP organization, tier,
project, resource, environment and managed-by labels are exposed. The bridge
already copies project/resource/environment identifiers into these labels.

```json
{
  "items": [{
    "name": "tenant-acme-prod/Postgres/postgres-orders",
    "kind": "service",
    "labels": {
      "aep.aenix.io/project": "payments",
      "aep.aenix.io/resource": "orders-db",
      "aep.aenix.io/environment": "prod"
    },
    "application": {
      "name": "postgres-orders",
      "namespace": "tenant-acme-prod",
      "consoleUrl": "https://console.example.org/tenant-acme-prod/postgres-orders"
    },
    "claim": {
      "name": "orders-db",
      "generation": 2,
      "conditions": [{
        "type": "Ready", "status": "False",
        "reason": "Updating",
        "message": "Waiting for the applied spec and current HelmRelease generation"
      }]
    }
  }]
}
```

`kind` is `cluster` or `service`; `name` uniquely identifies a row. Labels carry
human-readable display names and resource/project/environment identifiers.
Resource cards match `openchoreo.io/resource` and `openchoreo.io/project`
annotations against these labels; aliases must be normalized by the read service
if display names differ from identifiers. `application.consoleUrl` must be an
HTTP(S) console link. It is omitted unless `--console-url-template` is set;
this Go template receives `Namespace`, `Kind` (the Cozystack kind), and `Name`.
Rendered links must be HTTP(S) without embedded credentials.

In v0, application clusters and ServiceClaims are not read directly.
`claim.name` is the name portion of the app annotation
`aep.aenix.io/claim-ref` (`<namespace>/<name>`); it is empty when absent,
including for operator clusters. `claim.generation` is the **application**
generation, not an asserted ServiceClaim generation. Conditions are computed
with `bridge.Readiness(app, nil, false)`: app `Ready` becomes `Provisioned`;
`WorkloadsReady` is the source of `Ready`, but without HelmRelease and spec-match
evidence it is conservatively overridden to `Ready=False`, reason `Updating`.
The first false app `Ready` or `WorkloadsReady` condition becomes
`Degraded=True`; otherwise `Degraded=False`. Missing source conditions are
Unknown/Pending. Source `observedGeneration` values remain unchanged so stale
observations cannot become current. No synthetic claim generation or successful
HelmRelease observation is invented. Consequently a healthy app remains
Updating in v0; confirming Ready requires a future extension with more evidence.

For the portal, a current `Degraded=True` wins over `Ready=True`; a current
`Ready=True` is Ready; everything else (including stale or absent conditions)
is Updating. The message/reason is displayed without HTML interpretation.

### GET /v1/organizations/{org}/changes

Requires organization `approver` or `auditor`; `admin` alone does not grant
this read. The current portal only enables its Changes page for `approver`.
Returns `{"items": [ChangeRequest, ...]}`,
using the existing `aep.aenix.io/v1alpha1` object shape. Include metadata `name`
and `resourceVersion`, spec `organization`, `requester`, `operation`, `target`,
`justification`, optional `window`, and status `phase` and `approvals`.
Requests are read from `tenant-<org>`, matching the change service default;
`--org-namespace-template` must match the change service if overridden. Results
also require `spec.organization` to match. Only the documented spec/status
fields (plus model), name, namespace and resourceVersion are projected; arbitrary
annotations, desired payloads and before snapshots are excluded to avoid
exposing credentials in application configuration. No Secret resources are read.

No pagination in this minimal contract; the service must return the complete
organization result. Large installations should extend both sides together.

### GET /v1/organizations/{org}/alerts

Returns the organization's on-call delivery state for every member: the
`AlertingReady` and `AlertDeliveryHealthy` conditions, the health of each
destination and the 200 most recent incidents. `?status=firing|resolved`
filters incidents. A read model older than three minutes is `stale: true` and
every destination is `unknown`. The portal shows it at `/aep/alerts`; see
[on-call alert delivery](alerting.md).

### GET /v1/organizations/{org}/compliance

Requires developer, platform, admin or auditor of that organization. Approver
alone does not grant access. Roles come from verified `aep-<org>-<role>` groups
or `/aep-<org>-<role>` groups or the Organization's configured external groups.
These external-group mappings apply only to compliance; `/v1/me` retains its
canonical-group contract. A missing Organization returns 403.
Missing/invalid token returns 401; missing membership returns 403; inaccessible,
invalid or wrong-owner snapshots return 503. Responses are `Cache-Control: no-store`.

```json
{
  "organization": "acme",
  "items": [{
    "tier": "prod",
    "stale": false,
    "snapshot": {
      "tier": "prod",
      "collectedAt": "2026-11-25T12:00:00Z",
      "policies": {"aep-prod-images": {"pass": 24, "fail": 1, "warn": 0, "error": 0, "skip": 0}},
      "failingResources": [{"policy": "aep-prod-images", "rule": "digest-only", "apiVersion": "v1", "kind": "Pod", "namespace": "dp-prod", "name": "orders"}],
      "failuresTruncated": false
    }
  }]
}
```

Each physical tier has an item. Before first collection its snapshot is `null`
and `stale` is true. Snapshots older than six minutes are stale. The operator
refreshes them every five minutes; the read API never contacts tier clusters.
Counts are per-policy result counts. At most 50 unique failing resource/rule
entries are returned in deterministic policy/resource order. Empty results do
not assert compliance. The portal Compliance page at `/aep/compliance` has the
tabs Policies, CIS, Vulnerabilities and Configuration; it displays per-tier
cards, stale/unknown status, coverage, counts, failing resources and findings,
and refreshes every minute. Switching organization cancels display of the previous response.

Each item also carries `scan` and `scanStale`: the Trivy and CIS summary of
the tier described in [compliance](compliance.md#stored-results) (state,
coverage, scanner version, database source, report times, counts by severity,
CIS totals, the active and last five runs, current policy exceptions). `scan`
is `null` before the first collection; summaries older than 12 minutes are
stale. A missing or stale summary is unknown, not clean. A summary with a
foreign owner, another tier or an unknown schema version returns 503.

### GET /v1/organizations/{org}/compliance/findings

Same access rules as `/compliance`. Query: `tier` (`nonprod` or `prod`, both
tiers of the profile when omitted), `kind` (`vulnerability` or
`configuration`), `severity` (`CRITICAL`, `HIGH`, `MEDIUM`, `LOW`, `UNKNOWN`),
`namespace`, `limit` (1..200, default 50) and `cursor` (the `nextCursor` of the
previous page). Findings are ordered by tier, then most severe first.

```json
{
  "organization": "acme",
  "items": [{
    "tier": "nonprod", "kind": "vulnerability", "severity": "CRITICAL",
    "id": "CVE-2021-36159", "namespace": "shop", "workload": "ReplicaSet/web",
    "container": "web", "image": "docker.io/library/alpine:3.14.0",
    "digest": "sha256:...", "package": "apk-tools",
    "installedVersion": "2.12.5-r1", "fixedVersion": "2.12.6-r0"
  }],
  "total": 1, "nextCursor": "", "stale": false, "truncated": false, "configured": true
}
```

`stale` is true when a tier has no summary or an old one; `truncated` when the
operator stored only the most severe 2000 findings of a tier. Pages written by
another collection than the summary return 503 until the next read.

### GET /v1/organizations/{org}/compliance/runs/{id}

Same access rules. Returns one stored CIS run as `{"organization": ..., "run":
{...}}`: benchmark, kube-bench version, state, start and completion time,
per-node state, per-section counts with `not-assessed` reasons, and controls
with remediation. Run ids come from the summary (`<tier>-cis-<time>`); an
unknown or malformed id returns 404.

Snapshots are read from `--namespace` (default `aep-system`), which must match
the operator namespace. The `charts/aep-read-api` chart configures this through
`complianceNamespace` and grants ConfigMap get access only in that namespace.

### GET /v1/organizations/{org}/audit/status

Requires platform, admin or auditor of that organization (canonical groups).
Returns the delivery state of the organization's audit stream to the SIEM
destinations of `spec.audit` (see [audit.md](audit.md)). Responses are
`Cache-Control: no-store`; an unreadable forwarder status returns 503.

```json
{
  "organization": "acme",
  "state": "healthy",
  "stale": false,
  "generation": 4,
  "configGeneration": 4,
  "updatedAt": "2026-12-02T12:00:15Z",
  "sources": [{"name": "management-watch", "category": "management", "lastSeen": "2026-12-02T12:00:01Z", "lastEvent": "2026-12-02T11:58:40Z"}],
  "lastEventAt": "2026-12-02T11:58:40Z",
  "queue": {"events": 0, "bytes": 0, "capacityBytes": 16777216, "lastSequence": 812},
  "destinations": [{
    "name": "sentinel", "type": "syslog", "format": "cef", "ready": true,
    "lastAttemptAt": "2026-12-02T11:58:41Z", "lastAckAt": "2026-12-02T11:58:41Z",
    "lastAckSequence": 812, "lastAckEventId": "4b1f...", "backlog": 0,
    "delivered": 812, "dropped": 0, "consecutiveFailures": 0
  }],
  "conditions": [
    {"type": "AuditSourcesReady", "status": "True", "reason": "Reconciled", "message": "Receiving from management-watch", "observedGeneration": 4, "current": true}
  ]
}
```

`state` is `notConfigured` without `spec.audit`; `unknown` when the forwarder
status is missing, older than two minutes or written for an older generation
(`stale` is then true); `healthy` only when AuditSourcesReady, AuditDestinationsReady and
AuditDeliveryHealthy are True for the current generation; `degraded` otherwise. A
source never seen has no `lastSeen` and is never counted as healthy. Errors are
reported only as a class (`config`, `auth`, `tls`, `network`, `timeout`,
`throttled`, `rejected`, `server`, `unacknowledged`) with the HTTP status and
time: no endpoint, credential or receiver message is returned. Status is read
from `aep-audit-status-<org>` in `--audit-namespace` (chart value
`auditNamespace`, default the compliance namespace). The portal Audit page at
`/aep/audit` shows it and refreshes every minute.

### GET /v1/organizations/{org}/projects/{project}/components/{component}/environments/{environment}/logs

Returns the OpenChoreo pod log response for a deployed component. Query:
`podName` (optional; a running pod of the binding is chosen when omitted),
`container`, `sinceSeconds` (1..604800; the last hour when omitted, so the
response stays bounded for long-running pods).

OpenChoreo authorizes its own pod log route
(`/api/v1/namespaces/{org}/releasebindings/{binding}/k8sresources/logs`) with
`releasebinding:view` and no environment context, so any organization reader
could read production pod logs there. This route first evaluates `logs:view`
for the exact environment through `/api/v1/authz/evaluates` with the caller's
token (a denied caller learns nothing about which deployments exist), then
checks that the release binding belongs to the requested project and component,
and only then reads the logs as the caller. By default
`developer` and `platform` hold `logs:view` in non-prod environments only;
granting production logs is an organization decision expressed in its roles.

Responses: 200 logs; 400 invalid names or `sinceSeconds`; 403 not a member or
no `logs:view` for the environment; 404 unknown environment, binding or pod;
502 OpenChoreo unavailable; 503 `openchoreoUrl` not configured.

Deny the direct OpenChoreo route at the OpenChoreo API entry point (path
`/api/v1/namespaces/*/releasebindings/*/k8sresources/logs`) so this route is
the only way to read pod logs. The read API must then reach OpenChoreo past
that entry: set `openchoreoUrl` to an internal address of the OpenChoreo
gateway (for example its Service) and `openchoreoHost` to the public API host
the gateway routes by. Prefer an internal TLS address where one exists; the
caller's token travels on this hop.

## Existing change API

`aep.changeApiUrl` is the change service base URL. The proxy preserves upstream
status codes and ETag. It allows only these routes:

- `POST /v1/changes`: JSON `{organization, operation, model, target, desired,
  justification}`, with `Idempotency-Key`. Requester is set by the change API.
- `GET /v1/changes/{org}/{name}`: returns `{id, request: ChangeRequest}`.
- `POST /v1/changes/{org}/{name}/decision`: JSON `{decision: "approve"|"reject"}`,
  with `If-Match` equal to the freshly fetched `metadata.resourceVersion`.

Creation and decision responses use `{id, request: ChangeRequest}`. On 412 the
UI clears detail and requires another read before a decision. Network retries
of an unchanged creation retain the same key; editing input creates a new key.
Closing and reopening the dialog starts a new intent. Check the existing
request before reopening after an uncertain response.

The dialog currently exposes the operation payload as JSON. Promote/rollback
use `{"releaseName":"..."}`. Resize (`resource-update`) accepts
`resourceRelease`, `resourceTypeEnvironmentConfigs`, and/or `retainPolicy`,
matching `internal/change/validate.go`. Restore payloads depend on the operation
handler. Password rotation can use `{}`. No password is returned to the UI.

## Local mock

From `portal`, run `yarn mock` (or the documented npx equivalent). It binds only
127.0.0.1:7100, accepts `Bearer demo-requester` and `Bearer demo-approver`, and
contains organization `acme`. It models creation, idempotency conflicts,
independent approvals, optimistic concurrency and list/detail reads. State is
in memory and disappears on restart. Run `node --test dev/mock.test.mjs`.

These opaque demo tokens are for direct API/proxy tests. Browser sign-in still
requires Keycloak and real API implementations accepting its tokens; no guest
provider or development authentication bypass is shipped in the portal.
