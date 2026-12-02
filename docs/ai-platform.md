# AI platform integration

The enterprise AI integration is under development. The organization API,
AI audit receiver, read-only MCP tools and portal views are implemented. AI
provisioning, bridge claims, governed lifecycle changes and cost ingestion are
not yet connected; setting `spec.ai` alone does not provision capacity.

## Organization policy

`Organization.spec.ai` declares per-tier GPU budgets and monthly token spending
limits, model requirements, external providers, guardrails, content logging and
a dedicated-gateway preference. For example:

```yaml
spec:
  quotas: {cpu: "32", memory: 64Gi, gpu: "6"}
  ai:
    tiers:
      nonprod:
        gpu: {h100-sim: 2}
        tokensMonthly: "500.00"
        models: {requireApproved: false, requireSigned: false, maxRiskClass: limited}
      prod:
        gpu: {h100-sim: 3}
        tokensMonthly: "2000.00"
        models: {requireApproved: true, requireSigned: true, maxRiskClass: high}
    externalProviders: []
    guardrails: {policy: default-bank, failMode: closed}
    contentLogging: hashed
    dedicatedGateway: false
```

This is a fragment to merge into a complete Organization. The sum of GPU
budgets must fit the tier's allocated `quotas.gpu`. A standard organization
splits quota between nonprod and prod, with the remainder assigned to nonprod.
A small organization has only nonprod. Validation errors identify the tier,
class, requested quantity and remaining available quantity. Token amounts are
nonnegative decimal strings, not floating-point JSON numbers.

## Audit

Configure a separate entry in the audit-forwarder's credentials JSON:

```json
{"token":"<at-least-32-character-service-token>","source":"cozyai-gateway","path":"/cozyai"}
```

The credentials file is an array of entries. Tokens cannot be shared between
sources. Send `POST /cozyai` with bearer authentication and a JSON array of
1–1000 records. Every record requires `version: aep.audit/v1`, `id`, `time`
(RFC3339), `action`, `actor`, `organization` and `resource`. The receiver
accepts only selected operational string fields in `details`; it drops prompts,
completions, keys and arbitrary nested payloads. The authenticated credential
sets the source, and the forwarder assigns sequence and hash-chain fields.
Invalid batches are rejected before appending; unavailable durable storage
returns 503 with `Retry-After`. Producers must retain and retry unacknowledged
batches. Delivery remains at least once with stable event IDs.

## MCP

`ai_usage` reads UsagePolicy status and its configured currency and budget.
`model_status` reads Model lifecycle conditions. Both require `org` and `tier`
(`nonprod` or `prod`); `model_status` optionally accepts an exact model name in
`service`. The existing token-to-organization binding, output limits and
redaction apply. Neither tool reads APIKeys or Secrets. The MCP tier role grants
only `get` and `list` on `ai.aenix.io` models and usagepolicies.

## Portal contract

The five read-only pages are `/aep/ai/models`, `/aep/ai/endpoints`,
`/aep/ai/keys`, `/aep/ai/systems` and `/aep/ai/evaluations`. Set the backend-only
`aep.aiApiUrl` to the cozyai organization API. The proxy forwards the user's
identity-provider token to `GET /v1/organizations/{org}/ai/{resource}?tier=...`;
it never substitutes a service credential. The upstream must authorize the
organization and tier and return an `items` array. Each item has
`metadata.name` and optional `status.phase` or `status.state`. The proxy
projects only these fields and does not expose key material. Unconfigured
upstreams return 503. Other AI routes and all mutations are denied.

The organization API adapter in cozyai is a required integration dependency;
these pages have not yet been validated against a running cozyai installation.
