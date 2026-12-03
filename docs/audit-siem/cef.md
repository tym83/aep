# CEF field mapping

A `syslog` destination with `format: cef` sends each event as one RFC 5424
record over TLS, framed by octet counting (RFC 6587), whose MSG is a CEF:0
record:

```
<132>1 2026-12-02T12:00:00.000000Z - aep-audit - cef - CEF:0|Aenix|AEP|1|delete|controlplane-aepcp delete|6|rt=1796205600000 art=1796205600412 externalId=4b1f... act=delete cat=controlplane-aepcp suser=alice@acme.example outcome=success cs1Label=organization cs1=acme cs2Label=resource cs2=secrets/tenant-acme/db cs3Label=stream cs3=management cn1Label=sequence cn1=812 cs4Label=hash cs4=9c0e... cs5Label=prevHash cs5=71d2... cs6Label=correlationId cs6=0f6c... msg={"auditID":"0f6c...",...}
```

## Syslog header

| Part | Value |
|---|---|
| PRI | Facility `local0` (16) and a severity derived from the CEF severity: 7 and above `err` (3), 5–6 `warning` (4), 4 `notice` (5), lower `info` (6) |
| TIMESTAMP | Event time in UTC with microseconds |
| HOSTNAME | `-` |
| APP-NAME | `aep-audit` |
| MSGID | `cef` |

## CEF header

| Header field | Value |
|---|---|
| Device Vendor | `Aenix` |
| Device Product | `AEP` |
| Device Version | Event schema version (`version` of the sealed record) |
| Signature ID | `action` |
| Name | `<source> <action>` |
| Severity | 7 when the operation failed or was denied; 6 deletions; 5 change request decisions and applications; 4 other writes; 2 reads and observations |

## Extension

| Key | Meaning | Sealed record field |
|---|---|---|
| `rt` | Event time, epoch milliseconds | `time` |
| `art` | Time the forwarder sealed the event, epoch milliseconds | `recordedAt` |
| `externalId` | Event ID; deduplicate on it | `id` |
| `act` | Action | `action` |
| `cat` | Registered sender | `source` |
| `suser` | Actor | `actor` |
| `outcome` | `success`, `failure` or `unknown` | Derived from the response code, result or change phase |
| `cs1` (`organization`) | Organization | `organization` |
| `cs2` (`resource`) | Resource as `<kind or resource>/<namespace>/<name>` | `resource` |
| `cs3` (`stream`) | Platform stream ID | `stream` |
| `cn1` (`sequence`) | Sequence number in the platform stream | `sequence` |
| `cs4` (`hash`) | Hash of the sealed record | `hash` |
| `cs5` (`prevHash`) | Hash of the previous record of the stream | `prevHash` |
| `cs6` (`correlationId`) | Kubernetes audit ID or OpenChoreo request ID, when present | `details.auditID`, `details.requestID` |
| `msg` | Source details as JSON | `details` |

Header fields escape `\` and `|`; extension values escape `\`, `=` and line
breaks (`\n`, `\r`), as the CEF specification requires. Extension values are
cut at 4000 bytes, and `msg` is left out when the whole record would exceed
8192 bytes. The CEF record is therefore not the sealed record and cannot be
hashed back to `cs4`: verification uses a JSON destination or the S3 archive,
where `externalId` and `cs4` find the full record.

An organization destination receives only that organization's events, so
`cn1` has gaps there; sequence continuity is checked on the platform stream.
