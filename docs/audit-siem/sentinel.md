# Microsoft Sentinel through the Azure Monitor Agent

Sentinel receives AEP audit events as CEF in the `CommonSecurityLog` table. The
forwarder sends CEF over syslog with TLS to a Linux collector VM; rsyslog on the
VM terminates TLS and hands the records to the Azure Monitor Agent (AMA), which
sends them to the Log Analytics workspace of Sentinel.

```
AEP audit forwarder --TLS 6514--> rsyslog on the collector VM --> AMA --> Log Analytics (CommonSecurityLog) --> Sentinel
```

## 1. Collector VM

Use a supported Linux distribution (for example Ubuntu 22.04) in Azure or an
Azure Arc-enabled server reachable from the management cluster's egress
address. Open TCP 6514 from that address only.

Install the Common Event Format solution from the Sentinel Content hub and open
the **Common Event Format (CEF) via AMA** data connector. Creating a data
collection rule there installs AMA on the selected VM.

## 2. Data collection rule

In the connector, create a data collection rule (DCR) for the VM:

- facility **LOG_LOCAL0**, minimum log level **LOG_INFO** (the forwarder uses
  facility `local0` with severities from `info` to `err`, see [cef.md](cef.md));
- no other facility is needed for AEP.

Then run Microsoft's CEF/AMA installation script on the VM as the connector
page shows it. It configures rsyslog to forward to AMA and to keep CEF records
out of the local syslog files.

## 3. TLS listener in rsyslog

Install `rsyslog-gnutls`, place the server certificate, key and the CA in
`/etc/rsyslog.d/tls/`, and add `/etc/rsyslog.d/05-aep-tls.conf`:

```
global(
  DefaultNetstreamDriver="gtls"
  DefaultNetstreamDriverCAFile="/etc/rsyslog.d/tls/ca.crt"
  DefaultNetstreamDriverCertFile="/etc/rsyslog.d/tls/tls.crt"
  DefaultNetstreamDriverKeyFile="/etc/rsyslog.d/tls/tls.key"
)
module(load="imtcp" StreamDriver.Name="gtls" StreamDriver.Mode="1" StreamDriver.AuthMode="anon")
input(type="imtcp" port="6514")
```

`AuthMode="anon"` accepts any client that completes TLS; to admit only the
forwarder, issue it a client certificate, put `tls.crt` and `tls.key` into the
destination's credentials Secret, and use `StreamDriver.AuthMode="x509/certvalid"`.
rsyslog's TCP input accepts the octet-counted framing the forwarder uses.
Restart rsyslog and check that it listens: `ss -ltn | grep 6514`.

## 4. AEP destination

```sh
kubectl -n aep-system create secret generic acme-audit-sentinel-ca --from-file=ca.crt=ca.crt
kubectl -n aep-system label secret acme-audit-sentinel-ca aep.aenix.io/audit-organization=acme
```

```yaml
spec:
  audit:
    destinations:
      - name: sentinel
        type: syslog
        format: cef
        endpoint: sentinel-collector.acme.example:6514
        caBundleSecretRef: {name: acme-audit-sentinel-ca}
```

The certificate of the collector must be valid for the endpoint's host name.
`AuditDestinationsReady` and the portal Audit page show whether the destination
connects; `AuditDeliveryHealthy` shows whether events keep flowing.

## 5. Queries

`CommonSecurityLog` maps the CEF extension to these columns:

| AEP | Column |
|---|---|
| Organization | `DeviceCustomString1` |
| Resource | `DeviceCustomString2` |
| Stream | `DeviceCustomString3` |
| Hash | `DeviceCustomString4` |
| Previous hash | `DeviceCustomString5` |
| Correlation ID | `DeviceCustomString6` |
| Sequence | `DeviceCustomNumber1` |
| Actor | `SourceUserName` |
| Action | `DeviceAction` (and `DeviceEventClassID`) |
| Sender | `DeviceEventCategory` |
| Outcome | `EventOutcome` |
| Details | `Message` |

The `ExternalID` column is an integer, so the AEP event ID may not appear
there; the hash in `DeviceCustomString4` is unique per event and serves as the
key.

```kusto
let AEP = CommonSecurityLog
  | where DeviceVendor == "Aenix" and DeviceProduct == "AEP"
  | summarize arg_max(TimeGenerated, *) by DeviceCustomString4;   // drop redelivered duplicates
// Denied or failed operations
AEP | where EventOutcome == "failure"
    | project TimeGenerated, Organization = DeviceCustomString1, SourceUserName, DeviceAction, Resource = DeviceCustomString2
```

```kusto
// Deletions in the last day
CommonSecurityLog
| where TimeGenerated > ago(1d) and DeviceVendor == "Aenix" and DeviceProduct == "AEP"
| where DeviceAction in ("delete", "deletecollection") or DeviceAction endswith ".deleted"
| project TimeGenerated, Organization = DeviceCustomString1, SourceUserName, DeviceAction, Resource = DeviceCustomString2
```

```kusto
// Organizations that went silent
CommonSecurityLog
| where TimeGenerated > ago(7d) and DeviceVendor == "Aenix" and DeviceProduct == "AEP"
| summarize Last = max(TimeGenerated) by Organization = DeviceCustomString1
| where Last < ago(1h)
```

The first query is a good base for a scheduled analytics rule; Sentinel
creates incidents from its results.
