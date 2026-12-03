# On-call alert delivery

An Organization with `spec.alerting` gets its own alert notifier: a small
service in `aep-<org>` that receives firing and resolved alerts and opens,
re-notifies and closes incidents in PagerDuty and Jira Service Management
(JSM). It is independent of RCA: on-call paging works when no SRE agent runs,
and forwarding alerts to the SRE agent is an optional, separate consumer of
the same events.

The operator installs and removes the notifier, generates its ingest
credentials, and reports `AlertingReady` and `AlertDeliveryHealthy` on the
Organization. The read API serves incidents and destination health at
`GET /v1/organizations/{org}/alerts`, and the portal shows them on the Alerts
page (`/aep/alerts`).

Opsgenie is not supported: Atlassian ends Opsgenie on 2027-04-05 and moves its
customers to JSM, whose Ops alerts API is the migration target. Organizations
that page through Opsgenie today configure a `jsm` destination.

## Configuration

```yaml
spec:
  alerting:
    destinations:
      - name: oncall
        type: pagerduty                     # pagerduty or jsm
        credentialsSecretRef: {name: pagerduty-acme}
        region: eu                          # us (default) or eu
      - name: ops
        type: jsm
        credentialsSecretRef: {name: jsm-acme}
    routes:
      - name: prod-critical
        match:                              # empty fields match everything
          tiers: [prod]
          severities: [critical]
        destinations: [oncall, ops]
        groupBy: [tier, project, component] # default: tier, project, component, environment, rule
        repeatInterval: 4h                  # re-trigger while firing, 5m to 168h
        suppressions:
          - weekdays: [sat, sun]            # recurring window in a time zone
            start: "01:00"
            end: "05:00"
            timeZone: Europe/Berlin
          - from: "2026-12-24T00:00:00Z"   # or an absolute window
            until: "2026-12-27T00:00:00Z"
      - name: everything-else
        destinations: [ops]
    rca:
      enabled: true                         # also forward to the SRE agent
```

Each destination names a Secret in `aep-<org>` that the platform repository
provides, as a SOPS Secret or an ExternalSecret. The operator never writes it.
A PagerDuty Secret holds the Events API v2 integration key under
`routing-key`; a JSM Secret holds the API key of an API integration under
`api-key`. `region` selects the vendor's US or EU endpoint; `endpoint`
replaces it with another base URL (for a proxy), and the two cannot be
combined. Rotating a Secret needs no restart: the notifier reads credentials
for every delivery, and deliveries that failed because a key was rejected are
retried as soon as the Secret changes.

Routes are evaluated in order. An event takes the first matching route, or
every matching route while `continue: true` is set. Without routes every
alert goes to every destination. An event that matches no route is
acknowledged with `routed: false` and dropped. The API server rejects a route that names an unknown
destination, and an organization with the `small` profile cannot route `prod`
alerts because it has no production tier.

`groupBy` decides what one incident is. Alerts with the same values in these
fields share one incident and one deduplication key; the incident resolves
when the last of them resolves. A suppression window holds new triggers of
its route until the window ends; resolutions are never held, so an incident
that resolves within the window is never paged. `repeatInterval` re-triggers
a still-firing incident under the same key, which PagerDuty and JSM treat as
an update of the open incident rather than a new one.

## Sending alerts

The notifier listens on `http://alert-notifier.aep-<org>.svc:8080`:

| Path | Payload |
|---|---|
| `POST /v1/ingest/observer` | the AEP event `aep.aenix.io/alerts/v1`, or the OpenChoreo Observer RCA payload |
| `POST /api/v1alpha1/rca-agent/analyze` | the Observer RCA payload, for senders configured for the SRE agent path |
| `POST /v1/ingest/alertmanager` | an Alertmanager webhook (version 4) |

An AEP event looks like this:

```json
{
  "apiVersion": "aep.aenix.io/alerts/v1",
  "organization": "acme",
  "status": "firing",
  "fingerprint": "checkout-error-rate",
  "occurrenceId": "2026-12-02T10:00:00Z/checkout-error-rate",
  "tier": "prod", "project": "shop", "component": "checkout",
  "environment": "production", "rule": "error-rate",
  "severity": "critical",
  "summary": "Error rate above 5%",
  "startsAt": "2026-12-02T10:00:00Z"
}
```

`status` is `firing` or `resolved`. `severity` is normalized to `critical`,
`error`, `warning` or `info`: common synonyms such as `page`, `high` or `p5`
are mapped, and unknown values become `warning`. The fingerprint identifies the alert across its life,
and the occurrence identifies one notification of it: a sender that retries
the same occurrence gets the same receipt back with `duplicate: true`, and no
second page is sent. The Observer payload has no resolved state and is always
a firing alert; Alertmanager sends both.

Every request is authenticated in one of four ways:

- a client certificate signed by the CA in `clientCA` (mutual TLS, when the
  chart enables TLS);
- `Authorization: Bearer <token>` with the ingest token;
- a projected ServiceAccount token with audience `aep-alert-notifier` from a
  ServiceAccount listed in `alerting.trustedServiceAccounts` of the operator
  chart, checked by TokenReview;
- an HMAC signature: `X-AEP-Timestamp` (Unix seconds, within five minutes)
  and `X-AEP-Signature`, the hex HMAC-SHA256 of `<timestamp>.<body>` with the
  ingest HMAC key. A signature is accepted once.

The operator generates the ingest Secret `alert-notifier-ingest` (keys
`token` and `hmac`) once and never overwrites it. To rotate, copy the current
values to `token-previous` and `hmac-previous`, write new ones, and remove the
previous keys once every sender uses the new values. An `alert-notifier-ingest`
Secret that the platform repository declares is used as it is.

A sender gets `202` only after the event is stored. If storage fails it gets
`503` and retries; nothing is acknowledged that could be lost by a restart.

### Where alerts come from

Organization tiers have no Alertmanager or observability plane that the
platform manages, so the platform wires the one sender it controls and
documents the rest:

- The aep-mcp alert router, which receives alerts from the OpenChoreo
  Observer, forwards the alerts of organizations with `spec.alerting` to their
  notifier instead of the SRE agent, with a projected token. Enable it with
  `alertRouter.notifier.enabled: true` in the aep-mcp chart; the operator
  chart trusts the router's ServiceAccount by default
  (`alerting.trustAlertRouter`). The notifier then pages and, with
  `rca.enabled`, forwards the original payload to the SRE agent.
- An Alertmanager that a team runs sends to the notifier with a receiver
  like this, reading the token from the ingest Secret:

```yaml
receivers:
  - name: aep
    webhook_configs:
      - url: http://alert-notifier.aep-acme.svc:8080/v1/ingest/alertmanager
        send_resolved: true
        http_config:
          authorization:
            credentials_file: /etc/alertmanager/secrets/aep-ingest/token
```

  Alert labels `tier` (or `aep_tier`), `project`, `component`,
  `environment` (or their `openchoreo_*` forms), `severity` and `alertname`
  fill the event fields; `summary` or `description` annotations
  fill the summary. For an Alertmanager outside the cluster, enable the
  chart's `ingress` (only `/v1/ingest` is exposed).

## Delivery

The notifier keeps one record per incident in a ConfigMap of its namespace
and writes it before answering the sender. Each destination is delivered by
its own worker, so a slow or failing vendor never delays another one.

PagerDuty receives Events API v2 `trigger` and `resolve` events with
`dedup_key` set to the incident key, `aep-<org>-<hash>`. JSM receives
`POST /v2/alerts` with the incident key as `alias`. JSM processes requests
asynchronously, so the notifier polls the request status until JSM confirms
the alert and records its ID; it closes the alert by that ID, or by alias
when the ID is unknown. If an incident resolves before its trigger was ever
delivered, nothing is sent to that destination.

A failed delivery is retried with full-jitter exponential backoff from two
seconds up to five minutes, honouring `Retry-After` (up to one hour). Timeouts, 408, 429 and 5xx answers
are retried. After 15 attempts, or at once on any other 4xx answer or a
redirect,
the delivery moves to the dead-letter state, which `AlertDeliveryHealthy`
reports. Dead letters are retried when the destination's Secret changes, and
a newer state of the incident (re-trigger or resolve) replaces them. RCA
forwarding is retried up to five times and never affects vendor delivery.

## Conditions

`AlertingReady`:

| Status, reason | Meaning |
|---|---|
| True, `NotConfigured` | no `spec.alerting` |
| True, the HelmRelease message | the notifier runs and every destination Secret has its key |
| False, `Pending` | Flux is installing or upgrading the notifier |
| False, `InvalidSpec` | the spec cannot be rendered (unknown destination, invalid time zone, `prod` routes on a `small` organization) |
| False, `CredentialsMissing` | a destination Secret or its key is missing; the message names the Secret, never a value |
| False, `ReleaseFailed` | the HelmRelease failed, with Flux's message |
| False, `NotConfigured` | the operator has no chart source (`alerting.chart`) |

`AlertDeliveryHealthy` is read from the notifier's read model:

| Status, reason | Meaning |
|---|---|
| True | every destination delivered, with the number of firing incidents |
| False, `Retrying` | deliveries are being retried; the message names destinations and the last error |
| False, `DeadLetters` | deliveries gave up; the message names destinations and the last error |
| False, `Stale` | the notifier has not reported for three minutes |
| False, `Unknown` | the notifier has not reported yet |

Neither condition holds the Organization `Pending`.

## Read API and portal

`GET /v1/organizations/{org}/alerts` returns, for every member of the
organization, the two conditions, the health of each destination (`healthy`,
`degraded` or `unknown`, with queued, retrying, suppressed and dead-letter
counts and the last error) and the 200 most recent incidents with the state
of each delivery. `?status=firing` or `?status=resolved` filters incidents. A
read model older than three minutes is reported as `stale` and every
destination as `unknown`, never as healthy. The portal's Alerts page shows the
same data and refreshes every 30 seconds.

## Metrics

`GET /metrics` on the notifier exposes:

- `aep_alert_notifier_ingested_total{source,result}`;
- `aep_alert_notifier_deliveries_total{destination,result}`, where result is
  `delivered`, `pending`, `throttled`, `rejected` or `failed`;
- `aep_alert_notifier_backlog{destination}`,
  `aep_alert_notifier_dead_letters{destination}` and
  `aep_alert_notifier_destination_healthy{destination}`;
- `aep_alert_notifier_firing_incidents`.

## Operator and chart settings

The operator chart's `alerting` block sets the notifier chart and its source
(the defaults follow the release, like the ITSM bridge), the read API
ServiceAccount that may read the read model (`aep-system/aep-read-api`), and
the ServiceAccounts trusted to send with projected tokens. The notifier chart
runs one replica with the `Recreate` strategy, because the state records
belong to one process. Its Role allows ConfigMaps in its own namespace and
reads only the ingest Secret and the destination Secrets by name.
`networkPolicy.enabled` restricts ingress to the listed sources.

Removing `spec.alerting`, or deleting the Organization, deletes the
HelmRelease, waits until Flux has uninstalled it, then deletes the incident
records, the read model and the ingest Secret. The namespace `aep-<org>` and
the platform's destination Secrets stay.

## Testing

Unit tests cover the lifecycle, retries, dead letters, suppression and
grouping with fake vendors. The end-to-end journey `TestAlerting` deploys
recording PagerDuty and JSM mocks in its own namespace, sets `spec.alerting`
on an organization, sends a firing alert twice and then its resolution, and
checks that each vendor saw one incident opened and closed under one key,
after a 429 and a 500 from PagerDuty and a 503 from JSM, with RCA enabled and
no SRE agent running. It restores the organization afterwards:

```sh
../cozystack-enterprise/stand/e2e-incluster.sh <branch> 'TestAlerting'
```
