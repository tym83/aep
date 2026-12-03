# SIEM packages for AEP audit

These files configure the receiving side of an organization's audit
destinations (`Organization.spec.audit`, see [../audit.md](../audit.md)). The
forwarder never administers a SIEM: the SIEM owner installs these files once,
then the platform only sends events.

| SIEM | Destination type | Files |
|---|---|---|
| Splunk Enterprise / Splunk Cloud | `splunk-hec` (recommended) or `syslog` with `format: cef` | [splunk/](splunk/) |
| Elasticsearch / Elastic Cloud | `elastic` | [elastic/](elastic/) |
| OpenSearch | `opensearch` | none required; add an ISM policy for retention |
| Microsoft Sentinel | `syslog` with `format: cef` through the Azure Monitor Agent | [sentinel.md](sentinel.md) |
| Any CEF collector (QRadar, ArcSight, others) | `syslog` with `format: cef` | [cef.md](cef.md) |

Every event carries a stable ID (`id`) and the hash of the sealed record
(`hash`). Delivery is at-least-once per destination, so a destination can
receive an event twice after a forwarder restart. Elastic and OpenSearch
deduplicate on the hash automatically; in Splunk and CEF-based SIEMs use the
event ID or the hash as the key, as the saved searches here do.

The sealed record is preserved everywhere: as the HEC `event` in Splunk, as
`event.original` in Elastic, as the syslog MSG with `format: json`, and as the
S3 archive. With `format: cef`, details beyond the CEF size limit stay only in
the JSON destinations and the archive.
