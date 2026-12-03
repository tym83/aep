# Audit pipeline

`cmd/audit-forwarder` runs on the management cluster. It watches ChangeRequests
and Organizations, accepts Kubernetes `audit.k8s.io/v1 EventList` batches at
`POST /kubernetes`, and accepts structured OpenChoreo audit records at
`POST /openchoreo`. All accepted events enter one persistent, hash-chained stream
before delivery to every configured sink. This implements the export component
of DESIGN §5.13, not the whole scenario 7 acceptance test.

## Event contract and verification

The JSON Schema is [event-v1.schema.json](../config/audit/event-v1.schema.json).
Each line of an export is one `aep.audit/v1` event:

| Field | Meaning |
| --- | --- |
| version | Schema and hashing protocol version; incompatible changes require v2 |
| stream, sequence | Stable installation stream ID and monotonically increasing number |
| id | Source event ID for semantic deduplication; retries can repeat it |
| time, recordedAt | Source time (or observation time), and durable ingestion time, RFC3339Nano |
| source, action | Source subsystem and operation/lifecycle event |
| actor | Source identity; `unknown` for Organization watch observations |
| organization, resource | Organization when available and resource identity |
| details | Source-specific evidence described below |
| prevHash, hash | Previous record SHA-256 (empty at genesis), current SHA-256 |

Hash algorithm: set `hash` to the empty string, then SHA-256 the UTF-8 output of
Go `encoding/json.Marshal(Event)` without a newline. Struct field order is
`recordedAt,version,stream,sequence,id,time,source,action,actor,organization,resource,details,prevHash,hash`;
empty organization/details are omitted. Nested map keys are sorted by Go's JSON
encoder; normal HTML escaping applies. This is a versioned Go encoding contract,
not RFC 8785. Use the supplied verifier rather than reserializing with a different
JSON encoder. Sequence numbers and hash continuity are both checked.

```sh
go build -o bin/audit-forwarder ./cmd/audit-forwarder
bin/audit-forwarder verify export.jsonl
bin/audit-forwarder verify --prev-hash="$TRUSTED_PREDECESSOR" \
  --last-hash="$TRUSTED_FINAL_HASH" day.jsonl
```

Preserve final hashes in an independently protected system. A chain alone cannot
detect wholesale replacement or tail truncation without a trusted checkpoint;
it is tamper evidence, not a signature. Empty exports are rejected. S3 retries
can produce overlapping chunks: assemble one stream by sequence, deduplicate
identical `(stream, sequence, hash)` records, reject conflicting hashes, then
verify. Do not concatenate different streams or sort by source timestamp.

Change events include `changerequest.created`, `.decided`, `.applied`, `.failed`
and `.observed` (status/notes/other transitions), plus `.deleted`. Details carry requester,
requesterGroups, operation, model, desired body/hash, justification, window, externalRef,
approvals with approver/evidence, notes, phase, target, conditions and the before
snapshots. `beforeSnapshotRef` identifies CR UID, resourceVersion and a content
hash; the snapshot is also embedded so deleting the CR does not erase it.
First observation reconstructs available lifecycle history; `recordedAt` makes
that distinction visible. Stable lifecycle IDs suppress repeats across watch
updates and restarts. `.applied` and `.failed` represent first observation of
those phases, not every apply attempt. Other phase changes remain in `.observed`.
Organization events contain UID, resourceVersion, generation and a spec hash;
they do not invent a human identity. Correlate their UID/resourceVersion with
Kubernetes API audit records for the actual writer and authorization result.

Kubernetes records retain user/groups, impersonated user, object reference,
response status, stage and authorization annotations. Request/response bodies
are deliberately excluded. Filtering accepts `aep.aenix.io`,
`apps.cozystack.io`, `openchoreo.dev` and its subgroups; this receiver does not collect workload-cluster audit.
Snapshots, approval evidence and notes can contain confidential information:
restrict SIEM access and redact at the producer where necessary.

## Persistence and sink behavior

The PVC contains an atomic `state.json` with pending events, chain head and watch
observation checkpoints. Every append writes a mode-0600 temporary file, fsyncs,
renames and fsyncs the directory before returning HTTP 204. A process-level lock
prevents two writers. Run one replica with `Recreate` and a filesystem providing
POSIX rename/fsync/flock; do not share the PVC between forwarders. Preserve the
PVC across upgrades/uninstalls and keep the stream name stable. A lost PVC needs
a new stream ID and an explicit gap report; never silently reset a stream.

The state defaults to 64 MiB, including observation checkpoints. Provision at
least twice that size for atomic rewrites plus filesystem overhead. This simple
bounded spool rewrites its state on each append/ack; it is intended for stage-1
volumes, not high-throughput logging. Checkpoints for deleted objects are pruned
after their deletion records are acknowledged. Monitor state size against capacity.

Each sink has its own durable cursor and receives at most 100 events per
batch, in order. A batch is acknowledged for the sink that accepted it; a
failing sink retries with backoff without re-delivering to the others, and the
spool keeps an event until every sink has acknowledged it. Delivery is
at-least-once per sink: after a crash before the acknowledgement is persisted,
that sink receives the batch again.
The receiver returns 503 with Retry-After on capacity/storage failure. Watches
stop consuming until persistence succeeds. Once admitted to the spool, events
are at-least-once subject to PVC durability. Watches are observations, not a
complete audit log: relisting after watch expiry cannot reconstruct deleted
objects or intermediate states. API-server audit must fill this gap.

- **OpenSearch:** HTTPS `_bulk`, NDJSON, stable document ID = chain record hash.
  Retryable failures prevent acknowledgment; permanent per-item 4xx failures
  are acknowledged after durable S3 dead-letter storage. Credentials are
  `OPENSEARCH_USERNAME` / `OPENSEARCH_PASSWORD`. Provision index permissions and
  a 30-day ISM retention policy separately; the forwarder never administers it.
- **Syslog:** TLS 1.2+, RFC5424 with RFC6587 octet framing, local0/info, JSON MSG.
  The header timestamp uses microseconds as required by
  [RFC5424](https://www.rfc-editor.org/rfc/rfc5424); JSON retains full precision.
  Configure `--syslog-address=host:6514`; system CA roots verify the server.
  TCP/TLS confirms transport only: RFC5424 offers no durable application ACK.
  Receiver-side loss after a successful write is not covered. Use S3/OpenSearch
  in parallel for durable acknowledgment.
- **S3:** HTTPS; `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, optional
  `AWS_SESSION_TOKEN`. Keys are `prefix/stream/YYYY-MM-DD/first-last-hash.jsonl`,
  partitioned by UTC ingestion day. These immutable chunks form the daily export;
  no append/overwrite of a single daily object is required. Enable versioning,
  Object Lock and default compliance retention on the bucket **before use**.
  Default retention is inherited; the writer needs PutObject, not DeleteObject
  or retention-bypass permissions. Retried PUTs can create additional locked
  versions. Bucket encryption/KMS and retention are deployment responsibilities.

## Installation and monitoring

Release builds publish the forwarder image through the images workflow, and the
platform chart pins it: `image.tag` defaults to the release version
(`global.aepVersion`, else the chart's appVersion), and the digest is taken from
`global.aepDigests` for that version or from `image.digest`, which must be a
`sha256:` digest. An empty digest deploys the tag alone. Provide:

- `aep-audit-tls`: `tls.crt` and `tls.key`, with Service DNS in the certificate SAN.
- `aep-audit-token`: `sources.json`, an array of credentials such as
  `[{"token":"<32+ random characters>","source":"aep-cp","path":"/kubernetes"},{"token":"<different 32+ random characters>","source":"gateway","path":"/openchoreo"}]`.
  Every credential is bound to one fixed source and path. Use different tokens
  for management, aep-cp and gateway senders; identity is never read from payloads.
  Pass the file via `--credentials-file`. S3 is required for durable dead letters.
- `aep-audit-sinks`: environment variables for configured sinks (may be empty
  for anonymous authenticated-by-network installations).
- At least one sink URL/address; configure S3 and SIEM in parallel for production.

```sh
helm upgrade --install aep-audit charts/aep-audit-forwarder -n aep-system \
  --set image="$AUDIT_IMAGE_DIGEST" --set opensearchURL=https://search.example \
  --set s3Endpoint=https://s3.example --set s3Bucket=aep-audit
```

The chart grants only list/get/watch on the two AEP resources. Pods satisfy
restricted Pod Security, and carry Cozystack's API-access label. Restrict ingress
to API servers/log shippers and egress to DNS, Kubernetes and configured sinks
using site network policies. Pin Tier-0 nodes with nodeSelector/tolerations.
Private CA bundles can be mounted by a deployment overlay and selected with
`SSL_CERT_FILE`; no TLS verification bypass is provided. Tokens/certificates are
loaded at startup; roll the pod on rotation.

`GET /healthz` is process health, not successful export. `/metrics` exposes
`aep_audit_pending_events` and `aep_audit_oldest_pending_seconds` over HTTPS,
and per sink `aep_audit_sink_backlog_events{sink}` and
`aep_audit_sink_oldest_pending_seconds{sink}`; organization delivery has its own
metrics, see [Per-organization SIEM delivery](#per-organization-siem-delivery).
Scrape internally; alert at 240 seconds and page at 300 seconds to enforce the
≤5-minute SIEM target. Also alert on PVC utilization, receiver 503s, export retry
logs and source audit backend failures. On backlog: fix the failing sink, verify
head continuity, watch the oldest pending age fall; never delete the spool to
clear an alert. These metrics do not prove that upstream sources are emitting:
use a synthetic API write and confirm its identity in every sink.

## Kubernetes audit configuration: Kamaji and Cozystack

The example [policy](../config/audit/policy.yaml) uses Metadata for the two
management API groups and openchoreo.dev on the aep-cp apiserver. Add each
served *.openchoreo.dev subgroup explicitly at Metadata level; Kubernetes audit
policy group matching does not support suffix wildcards. Mount it with the [webhook kubeconfig](../config/audit/webhook-kubeconfig.example.yaml),
CA and per-source token in a Secret named `aep-audit-apiserver` in a
**platform namespace tenants cannot read**, never a `tenant-*` namespace.
Keys: `policy.yaml`, `webhook.yaml`, `ca.crt`, `token`. Control-plane pods
must be hosted where this protected Secret can be mounted; Kubernetes cannot
mount a Secret from another namespace. If the installation hosts those pods in
tenant-readable namespaces, change that isolation before enabling this integration.
Keep forwarder credentials and sink credentials in the same protected trust boundary.

Kamaji has two different API layouts; do not confuse them:

| Object | Arguments | Volumes | Mounts |
| --- | --- | --- | --- |
| TenantControlPlane | spec.controlPlane.deployment.extraArgs.apiServer | spec.controlPlane.deployment.additionalVolumes | spec.controlPlane.deployment.additionalVolumeMounts.apiServer |
| KamajiControlPlane (Cluster API provider) | spec.apiServer.extraArgs | spec.deployment.extraVolumes | spec.apiServer.extraVolumeMounts |

See the [Kamaji API reference](https://kamaji.clastix.io/reference/api/) and
[TenantControlPlane example](../config/audit/kamaji.example.yaml). Append the
example flags and mounts to existing arrays. Cozystack/CAPI reconciles these
objects: a direct TCP patch is not a persistent installation method.

The inspected local Cozystack `packages/apps/kubernetes` checkout exposes
`controlPlane.apiServer.extraArgs`, `.extraVolumes`, `.extraVolumeMounts` through
its chart to KamajiControlPlane. The same example becomes:

```yaml
controlPlane:
  apiServer:
    extraArgs:
      - --audit-policy-file=/etc/aep-audit/policy.yaml
      - --audit-webhook-config-file=/etc/aep-audit/webhook.yaml
      - --audit-webhook-version=audit.k8s.io/v1
      - --audit-webhook-mode=batch
      - --audit-webhook-batch-max-wait=5s
    extraVolumes:
      - name: aep-audit
        secret: {secretName: aep-audit-apiserver}
    extraVolumeMounts:
      - {name: aep-audit, mountPath: /etc/aep-audit, readOnly: true}
```

This local capability is **not evidence that the installed Cozystack 1.7.x
package exposes it**. Check the shipped values schema and rendered KCP/TCP
before rollout. If absent, the upstream item is to expose and validate these
three fields through the Kubernetes application API/chart and preserve them
through reconciliation. Do not patch the generated Deployment. Configure Talos
management API-server audit separately through the supported Talos machine
configuration; tenant flags do not audit management-cluster writes. That
management-cluster enablement remains a site/upstream Cozystack integration item.

Batch mode may lose in-memory events during API-server failure or overflow; alert
on its audit backend errors. Stronger blocking modes change API availability
and require separate testing. On a staging cluster, validate a write by a known
user reaches the receiver with correct auditID/user/objectRef and survives a
sink outage. No live cluster validation was performed for this implementation.

## OpenChoreo coverage and remaining gaps

[OpenChoreo's audit documentation](https://openchoreo.dev/docs/platform-engineer-guide/audit-logging/)
describes structured audit records for API writes, including denied results,
with actor/resource identity and correlation IDs. It documents `AUDIT-LOG`
collection through observability modules and warns that the format is beta.
Unauthenticated requests and ordinary reads are not covered. Role changes are
audited; this does not imply that every internal authorization evaluation emits
an independent event.

OpenChoreo emits these records only with the control-plane value
`openchoreoApi.config.audit.enabled: true`, which also requires an
`observabilityPlaneRef`; the records are written to the API pods' stdout with
the message `AUDIT-LOG`. The forwarder collects them itself: set
`openchoreoAudit.kubeconfigSecret` to a Secret with key `kubeconfig` for the
[log-reader identity](../config/audit/openchoreo-log-reader.yaml) on the
OpenChoreo control-plane cluster. Each newly seen API pod is read from
`--openchoreo-audit-lookback` (default 10 minutes) before now, reconnects resume
from the last record, and overlap duplicates are dropped by event ID;
duplicates across forwarder restarts carry the same ID. Records lost to log
rotation or pod deletion before collection are not recoverable here.
Alternatively, a log shipper may POST each record to `/openchoreo` with the
bearer token. Both paths accept `event_id`, `event_time`, `action`, `result`,
`actor`, `resource` and `request_id`; `actor.id` carries the human or service
identity. Verify the emitted schema
against the stand's pinned **1.4.0-m.3** before enabling: current documentation
is not a tag-specific emission test. Older wiring gaps are tracked in
[upstream issue 3343](https://github.com/openchoreo/openchoreo/issues/3343).
Do not claim OpenChoreo coverage until a real allowed and denied API write both
arrive; record any schema/middleware gap against that pinned version.

Not implemented here: Keycloak/Argo CD ingestion, production-change/approval
correlation alerts, OTLP/Kafka sinks, signatures, automatic source gap repair,
and SIEM-side provisioning (index templates, saved searches and connectors are
shipped as files in [audit-siem/](audit-siem/) for the SIEM owner to install).

S3 signing uses `AWS_REGION` (default `us-east-1`); set it to the bucket region.
The configured region avoids requiring bucket-location discovery permissions.

## Per-organization SIEM delivery

An organization sends its own audit stream to its own SIEM and archive
destinations by declaring them in `Organization.spec.audit`. The shared
forwarder demultiplexes the platform stream: every sealed event whose
`organization` is the organization's name and whose source category the
organization selected goes to a per-organization queue, and every destination
of that queue is delivered independently.

```yaml
apiVersion: aep.aenix.io/v1alpha1
kind: Organization
metadata:
  name: acme
spec:
  audit:
    sources: [management, kubernetes, openchoreo]   # default: all four categories
    destinations:
      - name: splunk
        type: splunk-hec
        endpoint: https://splunk.acme.example:8088
        credentialsSecretRef: {name: acme-audit-splunk}   # key token
        caBundleSecretRef: {name: acme-audit-ca}          # key ca.crt, optional
        splunk: {index: aep_audit, sourcetype: "aep:audit", ack: true}
      - name: elastic
        type: elastic
        endpoint: https://es.acme.example:9200
        credentialsSecretRef: {name: acme-audit-elastic}  # apiKey, or username and password
        elastic: {dataStream: logs-aep.audit-acme, pipeline: aep-audit-ecs}
      - name: sentinel
        type: syslog
        format: cef                                       # or json
        endpoint: ama-collector.acme.example:6514
        caBundleSecretRef: {name: acme-audit-ca}
      - name: search
        type: opensearch
        endpoint: https://search.acme.example
        opensearch: {index: aep-audit-acme}
      - name: archive
        type: s3
        endpoint: https://s3.acme.example
        credentialsSecretRef: {name: acme-audit-s3}       # accessKeyID, secretAccessKey, optional sessionToken
        s3: {bucket: acme-audit, prefix: aep, region: eu-central-1}
```

### Destinations

| Type | Transport | Delivered when | Payload |
|---|---|---|---|
| `splunk-hec` | HTTPS to `/services/collector/event`, `Authorization: Splunk <token>` | HTTP 2xx; with `ack: true`, only after the indexer acknowledges the batch on the destination's fixed channel | JSON envelope: `event` is the sealed event, `time` its event time, indexed fields `aep_id`, `aep_hash`, `aep_organization` |
| `elastic` | HTTPS `_bulk` with `create` into a data stream (default `logs-aep.audit-<org>`), API key or basic auth, optional ingest pipeline | Every item created, or 409 (already present: the document ID is the event hash) | ECS 8.11 document, sealed event in `event.original` |
| `opensearch` | HTTPS `_bulk` with `index` (default index `aep-audit-<org>`), optional basic auth | Every item indexed | Sealed event plus `detailsRaw` |
| `syslog` | RFC 5424 over TLS with octet-counting framing (RFC 6587), optional client certificate (`tls.crt`, `tls.key` in the credentials Secret) | Written to the TLS connection | `format: json`: the sealed event as MSG; `format: cef`: a CEF record, see [audit-siem/cef.md](audit-siem/cef.md) |
| `s3` | S3 PutObject with the destination's own static credentials | Object stored | Immutable NDJSON chunk of sealed events, as the platform S3 sink |

Only `https://` endpoints are accepted, and `syslog` takes `host:port`; there is
no plaintext or verification-bypass option. A Splunk HEC 400 or 413 response is
split down to the single rejected event, which is stored as a dead letter in the
platform S3 store and acknowledged; the batch around it is delivered. Permanent
per-item bulk failures are handled the same way.

Each referenced Secret lives in the forwarder namespace (`aep-system` by
default, operator flag `--audit-namespace`) and must carry the label
`aep.aenix.io/audit-organization=<org>`. The label is what binds a credential
to one organization: the forwarder refuses an organization configuration that
references a Secret labelled for another organization, so one organization
cannot read another organization's credentials by naming them. The
Organization spec and the configuration the operator writes contain Secret
names only.

### Sources and their identity

The organization of an event comes from the authenticated sender, never from
labels or fields of the payload:

- `management`: the forwarder's own watch on management resources; the
  organization is the resource's owning Organization.
- `kubernetes`: API server audit webhooks. A registration Secret labelled
  `aep.aenix.io/audit-source=kubernetes` with keys `token` and `source`
  registers a sender. If the Secret also carries
  `aep.aenix.io/audit-organization=<org>`, every event from that token belongs
  to that organization whatever the payload says; otherwise the organization is
  resolved from the namespace of the audited object (`<org>`, `tenant-<org>`,
  `tenant-<org>-nonprod`, `tenant-<org>-prod`) using the Organizations the
  forwarder watches, and events outside these namespaces stay in the platform
  stream only. The operator writes such a Secret for every ControlPlane with
  `spec.audit`.
- `openchoreo`: OpenChoreo API audit records, either posted by a log shipper to
  `/openchoreo` with a registered token, or collected by the forwarder from a
  Secret labelled `aep.aenix.io/audit-source=openchoreo-logs` (keys
  `kubeconfig` and `source`, optional `namespace`, `selector`, `container`).
  The operator writes this Secret for every ControlPlane with
  `spec.audit.openChoreoAPI`. When only the token in `kubeconfig` changes, the
  running collector switches to it without re-reading the logs.
- `cozyai`: Cozystack AI gateway records posted to `/cozyai`.

Registration Secrets and organization configurations are reloaded every 15 seconds; static credentials from
`--credentials-file` keep working alongside them. Every source reports a
heartbeat when it delivers or, for the internal sources, when it is alive, so a
silent source is visible as stale rather than as an empty stream.

### Independent cursors

The forwarder keeps one durable cursor per sink of the platform spool and, in
each organization queue, one durable cursor per destination. A batch is
acknowledged for the destination that accepted it, not for all of them, so:

- a failing destination does not cause re-delivery to healthy destinations;
  each retries with its own exponential backoff of up to one minute;
- events are trimmed from a queue only once every destination of that queue
  has acknowledged them;
- each organization queue is bounded (`--organization-queue-bytes`, chart
  `organizationAudit.queueBytes`, 16 MiB by default). When a destination stays down
  long enough to fill it, the oldest events are dropped from that queue only,
  counted as dropped for each destination that had not delivered them, and
  reported by `AuditDeliveryHealthy=False` with reason `BacklogOverflow`. Other
  organizations and the platform spool are unaffected. The platform S3 archive
  still holds every event.

Delivery remains at-least-once per destination: after a crash between delivery
and the durable acknowledgement, that destination receives the last batch
again. Elastic and OpenSearch deduplicate on the event hash; Splunk and syslog
receivers should deduplicate on `aep_id` / `externalId`.

An organization S3 export is a filtered subset of the platform stream: each
event's hash still verifies, but `prevHash` refers to the previous event of the
whole stream, so chain continuity is verified against the platform archive, not
the organization's export.

### Status, conditions and metrics

The forwarder writes `aep-audit-status-<org>` (key `status.json`) and
`aep-audit-status` (all sources) in its namespace every 15 seconds. They carry
source heartbeats, the last event time, queue size and, per destination, the
last attempt, last acknowledgement (time, sequence and event ID), backlog,
oldest pending event, delivered and dropped counts, consecutive failures and
the last error. Errors are reported only as a class (`config`, `auth`, `tls`,
`network`, `timeout`, `throttled`, `rejected`, `server`, `unacknowledged`,
`unknown`) with the HTTP status, never with a receiver message or credential.

The operator turns this into the Organization conditions `AuditDestinationsReady`,
`AuditSourcesReady` and `AuditDeliveryHealthy` (see [operator.md](operator.md#audit-delivery)),
the read API serves it at `GET /v1/organizations/{org}/audit/status`
([portal-api.md](portal-api.md)), and the portal shows it at `/aep/audit`.
Missing or stale status is always unknown, never healthy.

Forwarder metrics for organization delivery:

| Metric | Labels |
|---|---|
| `aep_audit_organization_queue_events`, `aep_audit_organization_queue_bytes`, `aep_audit_organization_queue_capacity_bytes` | `organization` |
| `aep_audit_organization_config_valid` | `organization` |
| `aep_audit_destination_ready`, `aep_audit_destination_backlog_events`, `aep_audit_destination_oldest_pending_seconds` | `organization`, `destination`, `type` |
| `aep_audit_destination_delivered_total`, `aep_audit_destination_dropped_total`, `aep_audit_destination_consecutive_failures`, `aep_audit_destination_last_ack_timestamp_seconds` | `organization`, `destination`, `type` |
| `aep_audit_destination_failures_total` | `organization`, `destination`, `class` |
| `aep_audit_source_last_seen_timestamp_seconds` | `source`, `category`, `organization` |

Alert when `aep_audit_destination_oldest_pending_seconds` exceeds 240 and page
at 300, as for the platform sinks.

### Vendor packages

[audit-siem/](audit-siem/) holds the receiving side for each SIEM: Splunk
`props.conf`, `transforms.conf` and saved searches; an Elastic index template,
ILM policy and the `aep-audit-ecs` ingest pipeline; the CEF field mapping; and a
guide for Microsoft Sentinel through the Azure Monitor Agent.

## Control plane API server audit

`ControlPlane.spec.audit` makes the operator wire the aep-cp API server to the
forwarder (condition `AuditReady`, see [operator.md](operator.md#controlplane-resource)):

```yaml
spec:
  audit:
    forwarderService: aep-system/aep-audit
    tokenSecretRef: {name: aep-cp-audit-token}   # optional; generated otherwise
    openChoreoAPI: true                          # also enable OpenChoreo API audit records
```

The operator registers source `controlplane-<name>` with a Secret in the
forwarder namespace, writes `aep-audit-apiserver` (audit policy, webhook
kubeconfig, forwarder CA from `aep-audit-tls`) into the tenant namespace, admits
the API server's egress to the forwarder with a CiliumNetworkPolicy, and only
then adds `--audit-policy-file`, `--audit-webhook-config-file`,
`--audit-webhook-mode=batch` and the Secret volume to the Kubernetes
application. A transient failure never removes flags that are already set;
removing `spec.audit` removes them and the registration. The policy records
metadata for write requests on AEP, Cozystack, OpenChoreo and RBAC resources.
With `spec.audit.openChoreoAPI` the operator also enables OpenChoreo's API
audit records and registers their collection without manual steps:

- the identity contract it installs on aep-cp includes ServiceAccount
  `openchoreo-control-plane/aep-audit-log-reader` with a Role that only allows
  get, list and watch on pods and `pods/log` in `openchoreo-control-plane`, and
  it lets the operator's scoped identity mint tokens for that account only;
- the operator mints a 24-hour token for it with a TokenRequest, writes Secret
  `aep-audit-source-oc-<name>` (label
  `aep.aenix.io/audit-source=openchoreo-logs`, source `openchoreo-<name>`, a
  kubeconfig for the aep-cp API server) into the forwarder namespace, and
  renews the token when less than twelve hours remain;
- `AuditReady` becomes True once both `controlplane-<name>` and
  `openchoreo-<name>` report heartbeats.

The forwarder reads the aep-cp API server at the address the operator uses, so
the forwarder namespace needs the same network path to the tenant as the
operator. Turning `openChoreoAPI` off removes the registration; deleting the
ControlPlane removes it with the cluster, where the log reader lives.

## Delivery and evidence boundaries

The hash chain proves continuity, not sender authenticity. Protect source credentials,
TLS trust and externally anchored hashes independently. A credential holder can
submit fabricated events for its assigned source.

EventList requests accept valid items while invalid identities/timestamps are counted
in `aep_audit_invalid_webhook_items_total` and written under the S3
`dead-letter/webhook/` prefix. A failed durable write returns 503; retries may
repeat accepted events. SIEM consumers must deduplicate by event `id` (scoped by
`source`), not timestamp or delivery count. Preserve chain sequence/hash for
continuity verification before semantic deduplication.

Monitor `aep_audit_state_bytes` against `aep_audit_state_capacity_bytes`.
Deletion checkpoints disappear only after delivery acknowledgement. Directory fsync
failure terminates the process so an uncertain durable head cannot be reused.

Syslog uses RFC5425 octet framing. The implementation does not truncate messages:
the maximum message is the full JSON event plus RFC5424 header, potentially several
MiB (webhook request limit 8 MiB; spool default 64 MiB). Configure the collector's
maximum message size to accommodate the largest accepted event and test it; a
collector with a typical 8 KiB/64 KiB cap can lose evidence. Use S3 as the durable
archive for large records.


Install [the index template](../config/audit/opensearch-index-template.json) using
`PUT /_index_template/aep-audit` before creating audit indices; adapt its pattern
if changing `--opensearch-index`. Existing conflicting mappings require a new
index. `details` is stored with `enabled:false` and `detailsRaw` retains its
JSON string, avoiding conflicts between heterogeneous evidence bodies.
The raw field is an indexing projection, not part of the sealed Event.

Permanent per-item OpenSearch 4xx errors go to `dead-letter/opensearch/` in S3,
increment `aep_audit_dead_letters_total`, and log `error.type` / `error.reason`.
408, 429, authentication/authorization failures and server errors remain retryable.
A dead-letter upload must succeed before acknowledgement. Every sink is attempted
even if another fails; delivery retries require SIEM deduplication by event id.
