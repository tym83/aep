# Splunk

## Receiving through HEC

1. Create an index, for example `aep_audit`, with the retention your policy
   requires.
2. Create an HTTP Event Collector token with that index allowed and, for
   guaranteed delivery, **Enable indexer acknowledgement**. The default
   sourcetype of the token does not matter: the forwarder sets `aep:audit`
   on every event unless `splunk.sourcetype` overrides it.
3. Install [props.conf](props.conf), [transforms.conf](transforms.conf) and
   [savedsearches.conf](savedsearches.conf) in an app on the search heads (and
   on heavy forwarders or indexers for the syslog path).
4. Store the token in a Secret in the forwarder namespace, labelled for the
   organization:

```sh
kubectl -n aep-system create secret generic acme-audit-splunk --from-literal=token="$HEC_TOKEN"
kubectl -n aep-system label secret acme-audit-splunk aep.aenix.io/audit-organization=acme
```

5. Add the destination:

```yaml
spec:
  audit:
    destinations:
      - name: splunk
        type: splunk-hec
        endpoint: https://splunk.example:8088
        credentialsSecretRef: {name: acme-audit-splunk}
        splunk: {index: aep_audit, ack: true}
```

With `ack: true` a batch counts as delivered only after the indexers confirm
it; without it, HTTP 200 means the HEC accepted the batch, not that it is
searchable. The forwarder uses one fixed acknowledgement channel per
destination. A private CA goes into a Secret with key `ca.crt`, referenced by
`caBundleSecretRef`.

Events arrive with `_time` set to the event time and the indexed fields
`aep_id`, `aep_hash` and `aep_organization`, so `aep_organization=acme` and
`aep_id=...` searches use the index without extraction.

## Receiving CEF over syslog

When syslog is the only path into Splunk (for example through Splunk Connect
for Syslog or a heavy forwarder with a TLS input), use `type: syslog`,
`format: cef` and assign the sourcetype `aep:audit:cef` to that input.
[transforms.conf](transforms.conf) extracts the CEF extension fields and the
props alias them to the same names as the HEC path.

## Saved searches

| Search | What it finds |
|---|---|
| AEP audit - denied or failed operations | Outcome `failure` (Kubernetes 4xx/5xx, denied OpenChoreo calls, failed changes) |
| AEP audit - deletions | Deletions of platform resources |
| AEP audit - change decisions | Approvals, rejections and applications of change requests |
| AEP audit - RBAC changes | Writes to roles and bindings |
| AEP audit - sequence gaps | Missing sequence numbers in the platform stream; an organization destination sees a filtered subset, so run it on a platform-wide index |
| AEP audit - silent organization | No AEP audit event from an organization in the last hour |
| AEP audit - duplicates | Events received more than once (expected rarely after forwarder restarts) |

Field names follow the Splunk Common Information Model Change data model where
one exists (`user`, `action`, `object`, `status`, `vendor_product`).
