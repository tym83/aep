# AI platform integration

AEP integrates cozyai tier policy, budgets, bridge keys, nine governed AI operations,
audit, costs, portal inventory and read-only MCP tools. Requires cozyai's
[organization contract](https://github.com/tym83/cozyai/blob/966e3bcca212d90791099896aecd86ee55fe8134/docs/contracts.md#aep-organization-policy-and-inventory-contract).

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
        models: {allowed: [approved-model], requireApproved: false, requireSigned: false, maxRiskClass: limited}
      prod:
        gpu: {h100-sim: 3}
        tokensMonthly: "2000.00"
        models: {allowed: [approved-model], requireApproved: true, requireSigned: true, maxRiskClass: high}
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

`ai_usage` reads current UTC-month token totals by model/batch from the public
organization API. Its numeric fields are `inputCount`, `outputCount` and
`cachedInputCount` (token counts); these names avoid credential redaction.
`model_status` reads model phase, digest and observed generation. Both require
`org` and `tier`; optional `service` selects one model. Set the MCP chart's
`aiApiUrl` (binary `--ai-api-url`) to a public HTTPS origin. The authenticated
caller token is forwarded without persistence or service-token substitution.
Configure a user-token audience accepted by both MCP and cozyai. Service-account
identities do not gain inventory access. Output limits/redaction still apply;
redirects, mismatched response scopes and oversized responses fail closed.
Direct AI CRD read permissions are disabled by default.

## Portal contract

The five read-only pages are `/aep/ai/{models,endpoints,keys,systems,evaluations}`.
Set backend-only `aep.aiApiUrl` to the cozyai HTTPS origin. The proxy forwards
the user's token to `GET /v1/organizations/{org}/ai/{resource}?tier=...` and
validates `{object:"list", organization, tier, data}`. It maps `data` to the
portal's `items` and projects only display fields, never key material. Missing
configuration returns 503; mutations and unlisted routes are denied.
Cozyai grants developer/platform/approver inventory reads, auditor only systems
and evaluations, and finance only usage. A global admin group grants no access.

## Cost collector

Set `charts/aep-cost-ledger` value `aiMeterURL` (binary flag `--ai-meter-url`)
and supply `AI_METER_TOKEN` in its existing credentials Secret. The token needs
the cozyai billing role. Only tiers declared in `spec.ai.tiers` are collected.
The adapter calls `/v1/usage/report?format=aep&tenant=...&from=...&to=...` and
adds only rows tagged `ai.aenix.io/product: tokens`, as category `AI`.

For app-cluster VM GPUs, the collector resolves device resource names through
the GPUClass catalog, groups existing capacity cost by tier and class, and calls
`/v1/usage/allocation` with the amount and provisioned GPU-seconds. The response
replaces that GPU component of the VM charge; it is never added on top of it.
CPU/RAM continue through OpenCost. Idle allocations remain `Unallocated` and
AI-system/endpoint tags are retained. Unknown GPU classes stay in the existing
VM accounting path. The workload cluster identifier is
`tenant-<org>-<tier>/kubernetes-apps-admin-kubeconfig`.

A response must conserve the supplied capacity cost and match organization,
tier, resource and RateCard. Invalid responses or unavailable feeds abort the
hour for retry. A currency mismatch emits a warning: foreign token rows are
excluded, while GPU capacity remains unallocated in the AEP currency. No
currency conversion is performed. The adapter has unit and HTTP contract tests;
the new cozyai allocation feed still needs a pinned integration release and a
live end-to-end test.

The operator now delivers each configured tier's `UsagePolicy/default` with the
active AEP RateCard currency, a monthly token budget and a 100% `block-new`
threshold. It refuses to adopt policies owned by another administrator. A
namespaced `AIOrganizationPolicy/default` replaces the inert `aep-ai-desired`
ConfigMap. Only the gateway writes its status. AIReady requires bootstrap Ready
with the current enrollment/defaults hash and, for every configured tier,
`status.observedGeneration == metadata.generation` plus `Enforced=True` with
that same `observedGeneration`. Missing, stale, deleting or denied policies stay
Pending. The old inert ConfigMap can be removed after migration.
Other organization steps continue, but the organization stays Pending. With no
`spec.ai`, this step does not contact cozyai and succeeds.

For LLM claims, set the operator chart's `aiGatewayURL` to the public HTTPS
cozyai API base (including `/v1`) and add `LLM` to the tier's allowed service
kinds. `cozystack-llm` accepts `model`, optional `aisystem`, and a decimal-string
`budgetMonthly` environment config. The bridge bounds the key budget by
`spec.ai.tiers.<tier>.tokensMonthly` and enforces the tier's explicit model
allowlist. The shared UsagePolicy enforces the total budget across keys.
Model approval/signature/provider restrictions still require the missing
organization-policy integration described above.

The connection Secret contains `base_url`, `model`, and `api_key`. The bridge
writes the first two; cozyai alone writes key material using the APIKey UID
ownership annotation. The bridge never reads that material. Key parameters are
immutable after binding. Production deletion retains both the APIKey (marked
`aep.aenix.io/orphaned`) and its Secret. Revocation and rotation are described below. Deleting a retained
claim does not revoke access.

`cozystack-bucket` uses Cozystack's native Bucket app, with one declared user
and optional object locking. It returns `endpoint` (HTTPS), `accessKey`,
`secretKey`, and `bucketName` from the projected user credentials. It does not
accept VM sizing fields or arbitrary app values. `cozystack-qdrant` uses the
native Qdrant app with the usual tier sizing bounds and returns `endpoint` and
`api_key`. The app's default internal HTTP endpoint is used. Enable these with
`Bucket`/`Qdrant` in allowed service kinds.

The Cozystack chart keeps the Qdrant API key private. The operator therefore
adds a `get` grant for the exact `<release>-apikey` Secret names of bridge
Qdrant bindings with matching organization, tier, cluster ID and deterministic
claim-derived name. The bridge cannot list/watch Secrets or read other names.
New bindings wait for this grant during the next organization reconciliation.
Removing a binding removes its grant. This avoids requiring a TenantSecret
projection or tenant-wide management Secret access.

`apikey-revoke` is now executable as a standard change: target kind `AI`,
target name equal to the APIKey name, environment `prod` or `nonprod`, and
`desired: {uid: <APIKey UID>}`. The handler captures a before snapshot and
rejects a changed or replaced target. It applies an expired timestamp and a
bridge revocation marker with field manager `aep-change`, then waits until
cozyai reports the current generation Expired. The APIKey stays as a tombstone;
the retained connection Secret is not read or modified. Revocation has no
rollback: issue a new key instead. The operator binds the change controller's
APIKey role in each tier namespace. Issuance and rotation are described below.

`model-approve` uses a normal change with an organization approver, target kind
`AI`, a tier environment, and desired `digest` (`sha256:<64 hex>`) plus optional
`trustRemoteCode`. It snapshots the model UID, spec and resolved digest before
approval, rejects later changes, and creates a GitOps-managed ModelApproval
with the approver identity and `aep-change` field ownership. Applied status
requires cozyai to validate the approval. Self-approval and both OIDC and
Kubernetes service-account decisions are excluded.

`model-promote` targets an existing production InferenceEndpoint and takes
`revision`, `digest`, `model`, `evaluation`, `safetyEvaluation`,
`baselineEvaluation`, and optional integer `weight` (default 10). Candidate and
safety evaluations come from nonprod; the baseline comes from prod and must
refer to a currently serving revision. Evaluation suites must match, and both
tier Models must resolve the requested digest with a signature and AI-BOM.
Missing/stale evidence, garak failures and quality regression add numeric
reasons to `AIAutomaticConditions` and require **two distinct humans**: an
organization approver and security. They do not automatically reject the
change. Conditions are read again immediately before application.

In the change service's existing `--policy-config`, `aiPromotion` maps each
organization to `maxFailureRate` (0..1), `maxRegressionPercent` (0..100), and
`metric` (a higher-is-better quality score; default `score`). Omitted thresholds
allow zero failures and zero regression. This policy file must be managed by
GitOps. Promotion preserves old revisions and divides the remaining traffic
proportionally; revision names cannot be assigned another digest or model.

`model-rollback` takes `revision` and `digest` and routes 100% to that retained
revision. It is standard-eligible only if that exact pair was already Applied
by model-promote/model-rollback to the same organization and production target.
The EvaluationSchedule producer's optional namespace, endpoint and evaluation
references are accepted with namespace/target confinement. The handler records
a before snapshot, checks for stale targets, and applies with `aep-change`.
EvaluationSchedule creation and rollback suspension are described below.

`ai-budget-change` targets the organization name with kind `AI` and a tier
in `environment`. Desired fields are only `gpu` and/or `tokensMonthly`.
Normal changes require the platform team. Standard changes require an explicit
`aiBudgetStandard.<organization>.<tier>` entry in the change policy file, with
per-class `gpu` ceilings and an optional decimal `tokensMonthly` ceiling. The
same quota validator is used by the operator and change handler. The handler
snapshots AI settings, quotas, profile and organization UID, replaces the
requested budget fields with UID/resourceVersion preconditions, and preserves
model/provider/guardrail policy. This requires the change controller's
organization-patch capability; HTTP callers still cannot patch organizations
directly through the change API.

GPU budgets now use cozyai's documented bootstrap enrollment contract. The
operator writes `ConfigMap/tenant-<org>-<tier>` in `aiBootstrapNamespace`
(default `cozy-ai`), labelled `ai.aenix.io/bootstrap=true` and GitOps-managed.
Its `config.json` uses `bootstrap.ai.aenix.io/v1alpha1` and one budget per class,
with `nominal == hard == spec.ai.tiers.<tier>.gpu[class]`. Chart pins and public
meter configuration inherit provider-owned `cozyai-bootstrap-defaults`.
Bootstrap resolves the AEP apps cluster and owns remote Kueue/ResourceQuota;
AEP never writes competing queues. GPUClass remains the provider hardware
catalog. AIReady waits for bootstrap and current gateway enforcement.

Organization teardown waits for bootstrap's enrollment finalizers before
removing workload-cluster credentials. Retained Bucket/Qdrant apps and AI keys
without a current Expired status block tenant deletion, even after their claims
are gone. Revoke AI keys through ChangeRequests before deleting the organization.

`apikey-issue` requires normal organization-approver approval. Desired fields
are `owner`, `project`, `component`, nonempty explicit `allowedModels`, decimal
`budgetMonthly`, `secretNamespace` (`dp-*`), `secretName`, and optional `aisystem`.
The handler confines the key to the organization's selected tier, checks the
model allowlist and token budget, and snapshots organization AI policy. It
creates a GitOps APIKey with workload secretTarget/key `api_key` and waits for
current Active status. It never reads or returns material. Model/provider trust
restrictions are enforced by cozyai AIOrganizationPolicy admission.

AI `credential-rotate` targets a retained APIKey by UID. The change controller
resolves the tier workload cluster, requests only Secret metadata, verifies the
APIKey ownership annotation and clears only the generated key field once per
change. cozyai revokes the previous key before generating its replacement. The
change waits for a new active key ID at the current generation; retries preserve
replacement material even if status updates lag. No key material is stored in
snapshots or returned by the change service. Resource credential rotation remains
unsupported. Tier RBAC grants access only to the named workload kubeconfig.

Production GitOps now accepts `APIKey` and `ModelApproval` declarations under
`production/ai/`. Require `apiVersion: ai.aenix.io/v1alpha1`, explicit namespace
`tenant-<org>-prod`, and annotation `ai.aenix.io/managed-by: gitops`. APIKey specs
must match the supported issuance contract: service owner, project/component,
explicit allowedModels, monthly budget and workload Secret target with key
`api_key`. ModelApproval declarations use model (kind Model), digest, optional
trustRemoteCode and future expiresAt. Exported approvedBy/changeRequest/reason
are accepted as historical metadata but never grant approval; AEP supplies new
identity and evidence after review. AEP generates the approval object's
name. Runtime status must be removed, as cozyai export already does.

Reviewed head and merge result must match. Deleting a declaration never revokes
production access. Existing keys cannot be overwritten by a new issuance change;
use explicit revoke or rotation requests. APIKey files support those requests
with aep.aenix.io/operation set to apikey-revoke or credential-rotate and an
aep.aenix.io/target-uid annotation; no key material enters the generated request. InferenceEndpoint, Model, UsagePolicy, AIGuardrails and AISystem intents are described below. Flux already excludes the entire
`production/` directory, so it does not contend with `aep-change`.

Model promotion installs one `EvaluationSchedule` per endpoint in production,
using the completed production baseline's suite, HTTPS addresses and workload
credential reference. It evaluates the promoted revision every minute, with the
organization's quality metric and regression ceiling. The upstream schedule
schema uses integer percentages, so fractional ceilings are rounded down. The
change remains Applying until the monitor is saved. Rollback suspends this
monitor; the next promotion replaces it. Missing production evaluation settings
or foreign schedule ownership block application. No Secret contents are copied.

`production/ai/` also accepts `InferenceEndpoint` declarations for existing
production endpoints. Add annotations `aep.aenix.io/operation` (`model-promote`
or `model-rollback`) and `aep.aenix.io/revision` naming the selected revision.
Promotion additionally requires `aep.aenix.io/evaluation`,
`aep.aenix.io/safetyEvaluation` and `aep.aenix.io/baselineEvaluation`. The selected
revision supplies the pinned digest, tenant Model and canary weight. The full
reviewed spec must equal the resulting revision change; unrelated endpoint
configuration edits are rejected at apply. The `mirror: false` export default is
normalized. Initial endpoint provisioning uses the explicit initial intent described below.

The e2e matrix includes AI model/endpoint/key reads and creates in both tiers,
key-material denial for every role, foreign-model invocation denial, content-log
access denial without a grant and AI costs for finance. Enabling the optional
`ai` acceptance configuration requires the public organization API adapter,
lightweight fixture specs, existing per-organization key/model identities and a
management cleanup credential. These are executable contract tests; they are
explicitly skipped when AI configuration is absent. No live AI matrix run has
been performed. Created fixtures are named and labelled with the run ID; cleanup
checks both and deletes only three allowed AI kinds with UID/resourceVersion
preconditions, including unexpected successful production writes.

`model-retire` requires distinct organization approver and platform identities,
normal model, production tier, the retiring Model UID and `migrations` mapping
endpoint names to `{revision, digest}`. Each replacement must already have been
Applied to that endpoint by a promotion/rollback. The handler preserves public
aliases, suspends the old canary monitor, removes retiring-model revisions and
routes traffic to the replacement. It waits for each endpoint's current-generation
Ready condition, rechecks consumers, then deletes the Model with UID/resourceVersion
preconditions and waits for finalizers. New consumers or drift require another
approval. Dependent models and LoRA adapters must be migrated separately before
requesting retirement; their presence blocks this operation. No automatic model
recreation or restoration of retired revisions is offered.

New key issuance (bridge and `apikey-issue`) requires `AIReady=True` for the
Organization's current generation. A stale or pending policy cannot authorize
new keys. Cozyai also enforces current policy on issuance and revokes denied
projected keys; readiness alone is not authorization.

Bootstrap readiness additionally checks `ai.aenix.io/bootstrap-observed-config`
against SHA-256 of the exact enrollment `config.json`, a NUL byte, and the exact
`cozyai-bootstrap-defaults` `defaults.json` (empty when absent). A Ready annotation
from an older budget or defaults revision is insufficient.

Gateway organization policy, public inventory and content-access contracts are
pinned together in the ai-contracts CI job.

For Kubernetes-level GitOps protection, enable cozyai's
`controller.gitopsWebhook` with TLS and configure its exact `trustedUsers` in the
provider's Git repository. Include the AEP operator, change controller and each
bridge reconciler identity: `system:serviceaccount:<aep-namespace>:aep-operator`,
`system:serviceaccount:<change-namespace>:<release>-controller`, and
`system:serviceaccount:<aep-namespace>:aep-bridge-<org>-<tier>`. Include the cozyai
controllers and nonprod Flux identities required by that installation. Do not
exempt ordinary user groups or API service identities. The webhook validates the
stored object's GitOps marker; public APIs must still enforce read-only behavior
when their own service identity is trusted.

AEP serializes AI changes per organization tier, with lease ownership bound to
both the controller instance and ChangeRequest. This covers retirement's model
and endpoint mutations together; separate tiers can progress independently.

Production GitOps also accepts Model retirement intent and monthly UsagePolicy
budget updates. A Model file requires `aep.aenix.io/operation: model-retire`,
`aep.aenix.io/target-uid` and `aep.aenix.io/migrations` containing the JSON endpoint
migration map. Its full spec must match the live Model before review and the
captured snapshot before execution. Removing the file alone never retires it.

A `UsagePolicy/default` file maps its monthly budget amount to
`Organization.spec.ai.tiers.prod.tokensMonthly`. The change service reads only
the named tier policy, verifies its organization ownership and rejects changes
to currency, prepaid mode, thresholds or any other policy field. The operator
continues to own and reconcile UsagePolicy; the importer does not introduce a
second writer. Explicit operation annotations must match the document kind.

The ChangeRequest API also declares `guardrail-change` and `content-log-access`
with normal human approval only, in `prod` or `nonprod`. Guardrail changes require
security; content access requires two distinct people, an organization auditor
and security. Self-approval, service accounts and system decisions cannot satisfy
these requirements. Both operations have executable handlers described below; content access is
consumed directly from the approved ChangeRequest by cozyai.

APIKey issuance and production GitOps imports support optional `spec.expiresAt`
(`desired.expiresAt` for a direct ChangeRequest). Use a future RFC3339 timestamp
with whole-second precision. The handler preserves the deadline, normalizes it
to UTC, and checks it again before issuance. A deadline that passes while the
request waits for approval prevents key creation; it never becomes an unlimited
key. The reviewed Git declaration includes this deadline in merge comparison.

APIKey issuance also preserves optional `limits` (`requestsPerMinute`,
`tokensPerMinute`, `maxConcurrency`) and `allowedCIDRs` from production GitOps
or the ChangeRequest desired payload. Limits must be positive integers within
the cozyai API's int32/int64 ranges; token limits are decoded without floating
point conversion. CIDRs support IPv4 and IPv6, with at most 64 distinct networks.
Malformed restrictions are rejected rather than dropped. An empty CIDR list
means any source address, matching cozyai; omitted limits use tenant defaults.

For externally managed material, `apikey-issue` accepts
`desired.externalSecretRef: {name: vault-key, key: OPENAI_API_KEY}` instead of
`secretNamespace`/`secretName`. GitOps accepts the matching native
`spec.externalSecretRef`. The reference is confined to the APIKey's management
tier namespace; AEP neither reads nor copies the Secret. The cozyai controller
activates the key and observes changes from the external secret manager. Exactly
one material source is required. Generated-key `credential-rotate` does not
rotate external material: rotate it through its owning secret manager. Explicit
`apikey-revoke` still revokes access without deleting the external Secret.


`guardrail-change` now creates or updates an `ai.aenix.io/v1alpha1` AIGuardrails
object in the selected tier. `desired.policy` is the full native spec: model,
tier, aiSystem, pii action map, injection, timeoutMillis and streamMillis.
All fields must be explicit; tier must match the change target. Production GitOps
accepts an AIGuardrails manifest with the same spec. A security human must approve.
The handler rejects foreign ownership, ambiguous model bindings and stale review
snapshots; updates use UID/resourceVersion preconditions and field manager
`aep-change`. Applied means the policy is persisted for request-time resolution,
not a live inference test. Restoring a previous policy requires another approved
change. The contract is pinned in CI to cozyai commit
`966e3bcca212d90791099896aecd86ee55fe8134` (PR #20, including merged guardrails). Install the matching
AIGuardrails service and authorizer before using it. No cozyai files were changed.


`content-log-access` binds a human requester to `target.name` (an existing
AISystem), `desired.namespace` (the exact organization tier), `desired.systemUID`
and `window.start/end` (at most 24 hours). The system must use encrypted-full
logging. Before approval AEP captures its UID/spec; execution rechecks that state
and distinct auditor/security approvals. Auditors may request this operation
through the API but cannot request unrelated changes with only that role.
The pinned cozyai ChangeRequests authorizer consumes the approved/applied AEP
ChangeRequest directly; no invented ai.aenix.io grant object is created. This is
an upstream contract deviation from the original generic object-apply plan.
Deletion or window expiry invalidates access; previously read content cannot be
recalled. Install the matching trusted authorizer before exposing content reads.

GitOps can request this operation with an AISystem manifest annotated
`aep.aenix.io/operation: content-log-access`, `aep.aenix.io/target-uid`,
`aep.aenix.io/access-start` and `aep.aenix.io/access-end` (RFC3339). Its complete
spec is a read precondition, not an update to the system. GitOps requester role
requirements still apply. No content is returned by AEP or stored in its audit.


Content approvals normalize Keycloak group paths and select one auditor and one
security decision from distinct eligible humans. This also works when either
or both approvers hold both roles. Other decision evidence is preserved.
CI checks the actual cozyai authorizer against a fixture emitted by AEP's HTTP
API, using a Go overlay without changing cozyai files. To run it locally:
`sh tests/contracts/cozyai-content.sh /path/to/cozyai`.
The check covers authorization metadata, not live content decryption. Deployment
must align the TokenReview username claim with AEP's authenticated username.

Initial production Model provisioning uses `model-approve` with `modelSpec` and
`sourceModel` in addition to digest/trustRemoteCode. The named nonprod Model must
be Ready at its current generation, and its full spec must equal the reviewed
spec. AEP snapshots its UID/spec/digest, creates the production Model only after
human approval, and waits for cozyai to report the identical acquired digest
before creating ModelApproval. It never adopts an existing foreign Model or
copies credential Secrets. Source credentials must be provisioned separately in
the production tier. GitOps uses a native Model with explicit operation
`model-approve`, `aep.aenix.io/source-model` and `aep.aenix.io/digest` annotations.

Initial InferenceEndpoint provisioning is an explicit `model-promote` mode:
`desired.initial: true`, a full `endpointSpec`, and one evaluated Model revision
at weight 100. GitOps selects it with `aep.aenix.io/initial: "true"`. The full
spec must match a current Ready nonprod endpoint of the same name; the production
Model must already be Ready at the requested digest. Source endpoint and model
UIDs are captured for review. AEP creates only an absent target, refuses adoption
or drift, and waits for current production Ready before recording Applied.

The first deployment has no prior production revision or production baseline:
it always requires distinct approver/security humans, records the numeric reason
`initial production baseline revisions=0, required=1`, and installs no automatic
rollback schedule. It is not a 10% canary. Establish a completed production
Evaluation baseline before the next normal promotion; that path retains canary
weights and automatic rollback. Once Applied, this first revision is eligible
as a previously applied rollback destination for later changes.

## Policy defaults, dedicated gateways and import coverage

The AEP subset maps `models.allowed` to `allowedModels.names`. Empty lists deny
models; omitted risk defaults to minimal. Allowed risks are minimal/limited/high.
Omitted logging defaults to off; other modes require a named guardrail policy.
Omitted failMode defaults to closed. Legacy external-provider names map to
`maxDataClassification: public`. Duplicate model/provider names are rejected.
Selectors and wider external data classifications are not part of Organization.spec.ai.

For `dedicatedGateway: true`, GitOps must also configure cozyai platform values
`gateway.dedicated.tenant-<org>-<tier>.ingress` (enabled/domain/tlsSecret).
The gateway acknowledges only the correct dedicated instance. Operator
`aiGatewayURL` accepts `{org}` and `{tier}` placeholders, for example
`https://ai.{org}-{tier}.example/v1`; match these hosts to the dedicated ingresses.
AEP does not provision a second competing Helm release.

Production imports cover all nine operations plus generated-key rotation:
Model creation/retirement, ModelApproval, initial/existing InferenceEndpoint,
APIKey generated/external material reference with restrictions and expiry,
UsagePolicy budget, AIGuardrails policy, AISystem content-access intent.
The full reviewed/merged declaration must match. AIOrganizationPolicy is derived
from Organization.spec.ai and is deliberately not imported as an independent
production writer; GPUClass is the provider catalog. EvaluationSchedule is
created by promotion. Arbitrary object creation and manifest deletion are not
implicit change operations. Nonprod objects use Flux directly.

The role matrix uses the public API for inventory and an explicit `aiKubernetes`
HTTPS management API endpoint for native create probes with the same OIDC user.
Configure the installation's nonprod Kubernetes roles and production restrictions
before live acceptance. Public write probes expect 405. No live cluster acceptance
is claimed by a unit test or compile-only run.
