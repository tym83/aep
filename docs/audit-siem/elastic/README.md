# Elasticsearch

The `elastic` destination writes ECS 8.11 documents with the bulk `create`
operation into a data stream, `logs-aep.audit-<org>` by default. The document
ID is the event hash, so a retried event is rejected as a conflict and counted
as delivered rather than stored twice. `event.original` keeps the sealed record
byte for byte as the forwarder hashed it, so an auditor can recompute the hash
from the SIEM copy.

## Install

Run these once in Kibana Dev Tools or with `curl` as a user allowed to manage
index templates, ILM and ingest pipelines:

```
PUT _ilm/policy/aep-audit
<ilm-policy.json>

PUT _ingest/pipeline/aep-audit-ecs
<ingest-pipeline.json>

PUT _index_template/aep-audit
<index-template.json>
```

The template sets `aep-audit-ecs` as the default pipeline, so
`elastic.pipeline` in the destination can stay empty; set it only to use
another pipeline. The pipeline adds `event.ingested`, `aep.recorded_at` and
`aep.details` (a flattened copy of the sealed record's details, searchable as
`aep.details.objectRef.resource: "roles"` and similar) without changing
`event.original`.

## Field mapping

| ECS field | From the sealed record |
|---|---|
| `@timestamp` | `time`: the source event time |
| `event.id` | `id` |
| `event.action` | `action` |
| `event.outcome` | `success`, `failure` or `unknown` from the Kubernetes response code, OpenChoreo result or change request phase |
| `event.type` | `creation`, `deletion`, `change`, `access`, `denied` or `info` from the action and outcome |
| `event.category` | `configuration` |
| `event.created` | `recordedAt`: when the forwarder sealed the event |
| `event.provider` | `source`: the registered sender |
| `event.severity` | Same value as the CEF severity, see [../cef.md](../cef.md) |
| `event.sequence`, `event.hash` | `sequence`, `hash` |
| `event.original` | The sealed record as JSON |
| `user.name`, `related.user` | `actor` (omitted when unknown) |
| `organization.name` | `organization` |
| `trace.id` | Kubernetes `auditID` or OpenChoreo `requestID` |
| `aep.stream`, `aep.sequence`, `aep.hash`, `aep.prev_hash` | Chain fields for verification |
| `aep.resource`, `aep.source`, `aep.version` | `resource`, `source`, schema `version` |
| `observer.vendor`, `observer.product` | `Aenix`, `AEP` |

## Credentials

Create an API key restricted to the data stream:

```
POST _security/api_key
{
  "name": "aep-audit-acme",
  "role_descriptors": {
    "aep_audit_writer": {
      "indices": [{"names": ["logs-aep.audit-acme"], "privileges": ["create_doc", "auto_configure"]}]
    }
  }
}
```

Store the encoded key (the `encoded` value of the response) as `apiKey`:

```sh
kubectl -n aep-system create secret generic acme-audit-elastic --from-literal=apiKey="$ENCODED"
kubectl -n aep-system label secret acme-audit-elastic aep.aenix.io/audit-organization=acme
```

Basic authentication with keys `username` and `password` works as well.

## Example queries

```
event.dataset:"aep.audit" and event.outcome:"failure"
event.dataset:"aep.audit" and event.type:"deletion" and organization.name:"acme"
event.dataset:"aep.audit" and event.action:changerequest.*
```
