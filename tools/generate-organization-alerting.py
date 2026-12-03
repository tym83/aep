"""Add spec.alerting to the hand-maintained Organization schema and its chart copy.

Run from the repository root; the result is idempotent.
"""
import json
from pathlib import Path

p = Path('config/crd/aep.aenix.io_organizations.yaml')
d = json.loads(p.read_text())
s = d['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']
props = s['spec']['properties']
label = r'^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'
dns = r'^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$'
hhmm = r'^([01][0-9]|2[0-3]):[0-5][0-9]$'
name = {'type': 'string', 'minLength': 1, 'maxLength': 63, 'pattern': label}
strset = lambda n, desc, items=None: {
    'type': 'array', 'maxItems': n, 'x-kubernetes-list-type': 'set',
    'items': items or {'type': 'string', 'minLength': 1, 'maxLength': 253}, 'description': desc}
enum = lambda *v: {'type': 'string', 'enum': list(v)}
destination = {
    'type': 'object', 'required': ['name', 'type', 'credentialsSecretRef'],
    'properties': {
        'name': dict(name, description='Destination name used by routes, status and metrics.'),
        'type': dict(enum('pagerduty', 'jsm'), description='Vendor protocol: PagerDuty Events API v2 or Jira Service Management Ops alerts.'),
        'credentialsSecretRef': {
            'type': 'object', 'required': ['name'],
            'description': 'Secret in aep-<org> provided by the platform repository: key routing-key (PagerDuty) or api-key (JSM). The operator never writes it.',
            'properties': {'name': {'type': 'string', 'minLength': 1, 'maxLength': 253, 'pattern': dns}}},
        'region': dict(enum('us', 'eu'), description='Vendor service region; default us.'),
        'endpoint': {'type': 'string', 'maxLength': 2048, 'pattern': '^https?://',
                     'description': 'Vendor base URL override: PagerDuty posts to <endpoint>/v2/enqueue, JSM to <endpoint>/v2/alerts.'},
    },
    'x-kubernetes-validations': [
        {'rule': "!has(self.endpoint) || !has(self.region)", 'message': 'Set either region or endpoint'},
        {'rule': "!self.credentialsSecretRef.name.startsWith('alert-notifier')", 'message': 'Destination credentials must not name an operator Secret'},
    ],
}
suppression = {
    'type': 'object',
    'description': 'Absolute window (from, until) or weekly recurring window (weekdays, start, end, timeZone).',
    'properties': {
        'from': {'type': 'string', 'format': 'date-time'},
        'until': {'type': 'string', 'format': 'date-time'},
        'weekdays': strset(7, 'Days the recurring window starts on; empty means every day.', enum('mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun')),
        'start': {'type': 'string', 'pattern': hhmm},
        'end': {'type': 'string', 'pattern': hhmm},
        'timeZone': {'type': 'string', 'maxLength': 64, 'description': 'IANA time zone; default UTC.'},
    },
    'x-kubernetes-validations': [
        {'rule': "has(self.from) == has(self.until)", 'message': 'from and until are set together'},
        {'rule': "has(self.start) == has(self.end)", 'message': 'start and end are set together'},
        {'rule': "has(self.from) != has(self.start)", 'message': 'A suppression is either absolute (from, until) or recurring (start, end)'},
        {'rule': "!has(self.from) || timestamp(self.from) < timestamp(self.until)", 'message': 'until must be after from'},
        {'rule': "has(self.start) || (!has(self.weekdays) && !has(self.timeZone))", 'message': 'weekdays and timeZone belong to a recurring window'},
    ],
}
route = {
    'type': 'object', 'required': ['name', 'destinations'],
    'properties': {
        'name': dict(name, description='Route name.'),
        'match': {'type': 'object', 'description': 'Conjunction of filters; an empty list matches any value.', 'properties': {
            'tiers': strset(2, 'Tiers.', enum('nonprod', 'prod')),
            'projects': strset(64, 'OpenChoreo projects.'),
            'environments': strset(64, 'OpenChoreo environments.'),
            'severities': strset(4, 'Normalized severities.', enum('critical', 'error', 'warning', 'info')),
        }},
        'destinations': dict(strset(16, 'Destinations receiving the matching alerts.', dict(name)), minItems=1),
        'groupBy': strset(5, 'Alert fields forming one incident and one dedup key; default tier, project, component, environment, rule.',
                          enum('tier', 'project', 'component', 'environment', 'rule')),
        'repeatInterval': {'type': 'string', 'maxLength': 32, 'pattern': r'^([0-9]+(\.[0-9]+)?(s|m|h))+$',
                           'description': 'Re-send the trigger of a still firing incident, between 5m and 168h; empty sends it once.'},
        'suppressions': {'type': 'array', 'maxItems': 16, 'items': suppression,
                         'description': 'Windows holding new triggers; resolutions of delivered incidents are never held.'},
        'continue': {'type': 'boolean', 'description': 'Evaluate the following routes after a match.'},
    },
}
props['alerting'] = {
    'type': 'object', 'required': ['destinations'],
    'description': 'On-call delivery of the organization: the operator runs the aep-alert-notifier chart in aep-<org> with an authenticated ingest, a durable outbox and PagerDuty/JSM adapters (docs/alerting.md).',
    'properties': {
        'destinations': {'type': 'array', 'minItems': 1, 'maxItems': 16, 'items': destination,
                         'x-kubernetes-list-type': 'map', 'x-kubernetes-list-map-keys': ['name']},
        'routes': {'type': 'array', 'maxItems': 64, 'items': route,
                   'x-kubernetes-list-type': 'map', 'x-kubernetes-list-map-keys': ['name'],
                   'description': 'Ordered routes; without routes every alert goes to every destination.'},
        'rca': {'type': 'object', 'required': ['enabled'], 'properties': {'enabled': {'type': 'boolean'}},
                'description': 'Forward firing alerts to the organization SRE agent, best effort and independent of paging.'},
    },
    'x-kubernetes-validations': [
        {'rule': "!has(self.routes) || self.routes.all(r, r.destinations.all(n, self.destinations.exists(d, d.name == n)))",
         'message': 'Every route destination must name a destination'},
    ],
}
rule = {'rule': "!has(self.alerting) || !has(self.alerting.routes) || self.profile != 'small' || self.alerting.routes.all(r, !has(r.match) || !has(r.match.tiers) || r.match.tiers.all(t, t == 'nonprod'))",
        'message': 'A small organization has only the nonprod tier; spec.alerting routes cannot match prod'}
rules = [v for v in s['spec'].get('x-kubernetes-validations', []) if v.get('message') != rule['message']]
s['spec']['x-kubernetes-validations'] = rules + [rule]
text = json.dumps(d, indent=2) + '\n'
p.write_text(text)
Path('charts/aep-operator/crds/aep.aenix.io_organizations.yaml').write_text(text)
