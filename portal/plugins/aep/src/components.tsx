import { useEffect, useState, useId } from 'react';
import { useApi } from '@backstage/core-plugin-api';
import { useEntity } from '@backstage/plugin-catalog-react';
import { Content, Header, Page, InfoCard } from '@backstage/core-components';
import {
  Button,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  TextField,
  MenuItem,
  Typography,
  Tabs,
  Tab,
} from '@material-ui/core';
import {
  aepApiRef,
  AIItem,
  AIResource,
  ComplianceTier,
  CISRun,
  Coverage,
  Finding,
  FindingsPage,
  SeverityCounts,
  Change,
  Cost,
  ChangeInput,
  Service,
  Session,
  serviceState,
} from './api';

export function useSession() {
  const api = useApi(aepApiRef);
  const [session, setSession] = useState<Session>();
  const [org, setOrg] = useState('');
  const [error, setError] = useState('');
  useEffect(() => {
    api
      .session()
      .then(s => {
        setSession(s);
        setOrg(s.organizations[0]?.name ?? '');
      })
      .catch(e => setError(e.message));
  }, [api]);
  return { session, org, setOrg, error };
}
export function OrgSelect({
  session,
  org,
  onChange,
}: {
  session?: Session;
  org: string;
  onChange: (value: string) => void;
}) {
  return (
    <TextField
      select
      label="Organization"
      value={org}
      onChange={e => onChange(e.target.value)}
    >
      {session?.organizations.map(o => (
        <MenuItem key={o.name} value={o.name}>
          {o.name}
        </MenuItem>
      ))}
    </TextField>
  );
}
export function ErrorMessage({ error }: { error: string }) {
  return error ? (
    <Typography role="alert" color="error">
      {error}
    </Typography>
  ) : null;
}
export function ServiceSummary({ service }: { service: Service }) {
  const state = serviceState(service);
  const url = /^https?:\/\//.test(service.application.consoleUrl)
    ? service.application.consoleUrl
    : undefined;
  return (
    <section>
      <h3>
        {['resource', 'project', 'environment']
          .map(k => service.labels[`aep.aenix.io/${k}`])
          .filter(Boolean)
          .join(' · ') || service.name}
      </h3>
      <p>
        {service.kind} — {state.phase}: {state.reason}
      </p>
      <p>
        Application: {service.application.namespace}/{service.application.name}
      </p>
      {url && (
        <a href={url} target="_blank" rel="noopener noreferrer">
          Open Cozystack console
        </a>
      )}
    </section>
  );
}
export function InfrastructurePage() {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [services, setServices] = useState<Service[]>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setServices(undefined);
    setError('');
    if (ctx.org)
      api
        .services(ctx.org)
        .then(r => {
          if (active) setServices(r.items);
        })
        .catch(e => {
          if (active) setError(e.message);
        });
    return () => {
      active = false;
    };
  }, [api, ctx.org]);
  return (
    <Page themeId="tool">
      <Header title="Organization infrastructure" />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <ErrorMessage error={ctx.error || error} />
        {services ? (
          services.map(s => <ServiceSummary key={s.name} service={s} />)
        ) : (
          <p>Loading infrastructure…</p>
        )}
        {services?.length === 0 && (
          <p>No bridge-managed services or clusters.</p>
        )}
      </Content>
    </Page>
  );
}
export function RequestChange({
  organization,
  target,
  operation = 'promote',
}: {
  organization: string;
  target: ChangeInput['target'];
  operation?: string;
}) {
  const fieldId = useId();
  const api = useApi(aepApiRef);
  const [open, setOpen] = useState(false);
  const [justification, setJustification] = useState('');
  const [desired, setDesired] = useState('{}');
  const [environment, setEnvironment] = useState(target.environment ?? '');
  const [op, setOp] = useState(operation);
  const [key, setKey] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [result, setResult] = useState('');
  const changed = () => setKey(crypto.randomUUID());
  async function submit() {
    setBusy(true);
    setError('');
    try {
      const value = JSON.parse(desired);
      if (!value || Array.isArray(value) || typeof value !== 'object')
        throw new Error('Desired state must be a JSON object');
      const response = await api.create(
        {
          organization,
          operation: op,
          model: 'normal',
          target: { ...target, environment },
          desired: value,
          justification,
        },
        key,
      );
      setResult(`Change requested: ${response.id}`);
      setOpen(false);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  const label =
    (
      {
        'resource-restore': 'Restore',
        'credential-rotate': 'Rotate password',
        'resource-update': 'Resize',
      } as Record<string, string>
    )[operation] ?? 'Request change';
  return (
    <>
      <Button
        onClick={() => {
          changed();
          setOpen(true);
        }}
        disabled={!organization}
      >
        {label}
      </Button>
      {result && <p role="status">{result}</p>}
      <Dialog
        open={open}
        onClose={() => {
          if (!busy) setOpen(false);
        }}
        fullWidth
      >
        <DialogTitle>Request change</DialogTitle>
        <DialogContent>
          <p>
            {target.kind}: {target.name}
          </p>
          <TextField
            select
            fullWidth
            id={`${fieldId}-operation`}
            label="Operation"
            value={op}
            onChange={e => {
              setOp(e.target.value);
              changed();
            }}
          >
            {[
              'promote',
              'rollback',
              'resource-update',
              'resource-restore',
              'credential-rotate',
            ]
              .filter(
                v =>
                  target.kind === 'Resource' ||
                  ['promote', 'rollback'].includes(v),
              )
              .map(v => (
                <MenuItem key={v} value={v}>
                  {v}
                </MenuItem>
              ))}
          </TextField>
          <TextField
            id={`${fieldId}-environment`}
            label="Environment"
            fullWidth
            value={environment}
            onChange={e => {
              setEnvironment(e.target.value);
              changed();
            }}
          />
          <TextField
            id={`${fieldId}-justification`}
            label="Justification"
            fullWidth
            required
            value={justification}
            onChange={e => {
              setJustification(e.target.value);
              changed();
            }}
          />
          <TextField
            id={`${fieldId}-desired`}
            label="Desired state (JSON)"
            helperText={
              op === 'promote' || op === 'rollback'
                ? 'Specify releaseName for the target environment.'
                : op === 'resource-update'
                ? 'Specify resourceRelease, resourceTypeEnvironmentConfigs or retainPolicy.'
                : 'Use the desired payload supported by the operation handler.'
            }
            fullWidth
            multiline
            value={desired}
            onChange={e => {
              setDesired(e.target.value);
              changed();
            }}
          />
          <ErrorMessage error={error} />
        </DialogContent>
        <DialogActions>
          <Button disabled={busy} onClick={() => setOpen(false)}>
            Cancel
          </Button>
          <Button
            disabled={busy || !justification.trim() || !environment.trim()}
            onClick={submit}
          >
            Submit request
          </Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
export function ResourceCard() {
  const { entity } = useEntity();
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [services, setServices] = useState<Service[]>([]);
  const [error, setError] = useState('');
  const annotations = entity.metadata.annotations ?? {};
  const organization =
    annotations['aep.aenix.io/organization'] ??
    annotations['openchoreo.io/namespace'] ??
    '';
  const project =
    annotations['openchoreo.io/project'] ??
    annotations['openchoreo.io/project-name'] ??
    '';
  const name =
    annotations['openchoreo.io/resource'] ??
    annotations['openchoreo.io/resource-name'] ??
    entity.metadata.name;
  const member = ctx.session?.organizations.some(o => o.name === organization);
  useEffect(() => {
    let active = true;
    setServices([]);
    if (member)
      api
        .services(organization)
        .then(r => {
          if (active)
            setServices(
              r.items.filter(
                s =>
                  s.labels['aep.aenix.io/resource'] === name &&
                  s.labels['aep.aenix.io/project'] === project,
              ),
            );
        })
        .catch(e => {
          if (active) setError(e.message);
        });
    return () => {
      active = false;
    };
  }, [api, organization, member, name, project]);
  return (
    <InfoCard title="Cozystack resource">
      <ErrorMessage error={ctx.error || error} />
      {services.map(s => (
        <section key={s.name}>
          <ServiceSummary service={s} />
          {['resource-restore', 'credential-rotate', 'resource-update'].map(
            op => (
              <RequestChange
                key={op}
                organization={organization}
                target={{
                  kind: 'Resource',
                  name,
                  project,
                  environment: s.labels['aep.aenix.io/environment'],
                }}
                operation={op}
              />
            ),
          )}
        </section>
      ))}
      {!services.length && <p>No accessible ServiceClaim binding.</p>}
    </InfoCard>
  );
}
export function EntityChangeCard() {
  const { entity } = useEntity();
  const a = entity.metadata.annotations ?? {};
  const ctx = useSession();
  const org =
    a['aep.aenix.io/organization'] ?? a['openchoreo.io/namespace'] ?? '';
  return (
    <InfoCard title="Protected environment changes">
      <p>
        Request promotion, rollback or a reviewed suggestion. Protected writes
        require approval.
      </p>
      <RequestChange
        organization={
          ctx.session?.organizations.some(o => o.name === org) ? org : ''
        }
        target={{
          kind: entity.kind === 'System' ? 'Project' : entity.kind,
          name:
            a['openchoreo.io/component'] ??
            a['openchoreo.io/resource'] ??
            a['openchoreo.io/project'] ??
            entity.metadata.name,
          project:
            entity.kind === 'System' ? undefined : a['openchoreo.io/project'],
        }}
      />
    </InfoCard>
  );
}
export function ChangesPage() {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [items, setItems] = useState<Change[]>([]);
  const [selected, setSelected] = useState<Change>();
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const approver = ctx.session?.organizations
    .find(o => o.name === ctx.org)
    ?.roles.includes('approver');
  useEffect(() => {
    let active = true;
    setItems([]);
    setSelected(undefined);
    setError('');
    if (ctx.org && approver)
      api
        .changes(ctx.org)
        .then(r => {
          if (active) setItems(r.items);
        })
        .catch(e => {
          if (active) setError(e.message);
        });
    return () => {
      active = false;
    };
  }, [api, ctx.org, approver]);
  async function detail(name: string) {
    setError('');
    try {
      setSelected((await api.change(ctx.org, name)).request);
    } catch (e) {
      setError((e as Error).message);
    }
  }
  async function decide(decision: string) {
    if (!selected) return;
    setBusy(true);
    setError('');
    try {
      setSelected((await api.decide(selected, decision)).request);
      setItems((await api.changes(ctx.org)).items);
    } catch (e) {
      setSelected(undefined);
      setError(
        `${(e as Error).message}. Reload the change before deciding again.`,
      );
    } finally {
      setBusy(false);
    }
  }
  return (
    <Page themeId="tool">
      <Header title="Changes" />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <ErrorMessage error={ctx.error || error} />
        {!approver ? (
          <p>The approver role is required.</p>
        ) : (
          <>
            <ul>
              {items.map(c => (
                <li key={c.metadata.name}>
                  <Button onClick={() => detail(c.metadata.name)}>
                    {c.metadata.name}
                  </Button>{' '}
                  {c.spec.requester} — {c.status?.phase ?? 'Draft'}
                </li>
              ))}
            </ul>
            {!items.length && <p>No changes.</p>}
            {selected && (
              <section>
                <h2>{selected.metadata.name}</h2>
                <p>Requested by: {selected.spec.requester}</p>
                <p>
                  {selected.spec.operation} —{' '}
                  {selected.status?.phase ?? 'Draft'}
                </p>
                <p>{selected.spec.justification}</p>
                <p>
                  Window:{' '}
                  {selected.spec.window
                    ? `${selected.spec.window.start} – ${selected.spec.window.end}`
                    : 'Default expiry'}
                </p>
                <ul>
                  {selected.status?.approvals?.map(a => (
                    <li key={a.user}>
                      {a.user}: {a.decision} ({a.role}) — {a.time}
                    </li>
                  ))}
                </ul>
                {['approve', 'reject'].map(d => (
                  <Button
                    key={d}
                    disabled={
                      busy ||
                      selected.status?.phase !== 'Pending' ||
                      selected.spec.requester === ctx.session?.username
                    }
                    onClick={() => decide(d)}
                  >
                    {d === 'approve' ? 'Approve' : 'Reject'}
                  </Button>
                ))}
              </section>
            )}
          </>
        )}
      </Content>
    </Page>
  );
}

export function ComplianceSummary({ tier }: { tier: ComplianceTier }) {
  return (
    <InfoCard title={`${tier.tier} compliance`}>
      {tier.stale && (
        <Typography role="status" color="error">
          Stale or unavailable report — compliance is unknown.
        </Typography>
      )}
      {tier.snapshot ? (
        <>
          <p>Collected: {tier.snapshot.collectedAt}</p>
          {Object.keys(tier.snapshot.policies).length === 0 ? (
            <p>No policy results reported yet.</p>
          ) : (
            <table>
              <caption>Policy results</caption>
              <thead>
                <tr>
                  <th>Policy</th>
                  {['Pass', 'Fail', 'Warn', 'Error', 'Skip'].map(k => (
                    <th key={k}>{k}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {Object.entries(tier.snapshot.policies)
                  .sort(([a], [b]) => a.localeCompare(b))
                  .map(([policy, counts]) => (
                    <tr key={policy}>
                      <th scope="row">{policy}</th>
                      {(['pass', 'fail', 'warn', 'error', 'skip'] as const).map(
                        k => (
                          <td key={k}>{counts[k]}</td>
                        ),
                      )}
                    </tr>
                  ))}
              </tbody>
            </table>
          )}
          <h3>Failing resources</h3>
          {tier.snapshot.failuresTruncated && (
            <p>
              Showing the first 50 failures, ordered by policy and resource.
            </p>
          )}
          <ul>
            {tier.snapshot.failingResources.map(f => (
              <li
                key={`${f.policy}/${f.rule}/${f.apiVersion}/${f.kind}/${f.namespace}/${f.name}`}
              >
                {f.policy} / {f.rule}: {f.kind} {f.namespace}/{f.name}
              </li>
            ))}
          </ul>
        </>
      ) : (
        <p>Waiting for the first collection.</p>
      )}
    </InfoCard>
  );
}

const severityKeys = ['critical', 'high', 'medium', 'low', 'unknown'] as const;

function coverageText(c: Coverage) {
  return `${c.assessed} of ${c.expected}`;
}

// ScanFreshness states when the scan summary was collected. A missing or
// stale summary is unknown, never a clean result.
export function ScanFreshness({ tier }: { tier: ComplianceTier }) {
  if (!tier.scan)
    return (
      <Typography role="status" color="error">
        No scan summary for {tier.tier} yet — scan results are unknown.
      </Typography>
    );
  return (
    <>
      {tier.scanStale && (
        <Typography role="status" color="error">
          The {tier.tier} scan summary is stale — scan results are unknown.
        </Typography>
      )}
      <p>Collected: {tier.scan.collectedAt}</p>
    </>
  );
}

function SeverityTable({
  caption,
  counts,
}: {
  caption: string;
  counts: SeverityCounts;
}) {
  return (
    <table>
      <caption>{caption}</caption>
      <thead>
        <tr>
          {severityKeys.map(k => (
            <th key={k}>{k[0].toUpperCase() + k.slice(1)}</th>
          ))}
        </tr>
      </thead>
      <tbody>
        <tr>
          {severityKeys.map(k => (
            <td key={k}>{counts[k]}</td>
          ))}
        </tr>
      </tbody>
    </table>
  );
}

export function CISSummary({
  tier,
  onOpenRun,
}: {
  tier: ComplianceTier;
  onOpenRun: (id: string) => void;
}) {
  const cis = tier.scan?.cis;
  return (
    <InfoCard title={`${tier.tier} CIS benchmark`}>
      <ScanFreshness tier={tier} />
      {cis && cis.state === 'NotConfigured' && (
        <p>CIS scanning is not enabled for this tier.</p>
      )}
      {cis && cis.state !== 'NotConfigured' && (
        <>
          <p>
            Benchmark {cis.benchmark || 'unknown'}, state {cis.state}
            {cis.reason ? `: ${cis.reason}` : ''}. Nodes assessed:{' '}
            {coverageText(cis.coverage)}.
          </p>
          {cis.active && (
            <p role="status">
              Run {cis.active.id} in progress on {cis.active.nodes.length}{' '}
              nodes.
            </p>
          )}
          {cis.runs.length === 0 ? (
            <p>Waiting for the first CIS run.</p>
          ) : (
            <table>
              <caption>CIS runs</caption>
              <thead>
                <tr>
                  <th>Run</th>
                  <th>State</th>
                  <th>Completed</th>
                  <th>Pass</th>
                  <th>Fail</th>
                  <th>Warn</th>
                  <th>Not assessed</th>
                </tr>
              </thead>
              <tbody>
                {cis.runs.map(r => (
                  <tr key={r.id}>
                    <th scope="row">
                      <Button size="small" onClick={() => onOpenRun(r.id)}>
                        {r.id}
                      </Button>
                    </th>
                    <td>{r.state}</td>
                    <td>{r.completedAt}</td>
                    <td>{r.totals.pass}</td>
                    <td>{r.totals.fail}</td>
                    <td>{r.totals.warn}</td>
                    <td>{r.totals.notAssessed}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}
    </InfoCard>
  );
}

export function CISRunDetails({ run }: { run: CISRun }) {
  return (
    <InfoCard title={`CIS run ${run.id}`}>
      <p>
        {run.benchmark}, kube-bench {run.scannerVersion}, {run.state},{' '}
        {run.startedAt} – {run.completedAt}
      </p>
      <table>
        <caption>Sections</caption>
        <thead>
          <tr>
            <th>Section</th>
            <th>Pass</th>
            <th>Fail</th>
            <th>Warn</th>
            <th>Not assessed</th>
          </tr>
        </thead>
        <tbody>
          {run.sections.map(sec => (
            <tr key={sec.id}>
              <th scope="row">
                {sec.id} {sec.text}
                {sec.state === 'not-assessed' && (
                  <div>Not assessed: {sec.reason}</div>
                )}
              </th>
              <td>{sec.counts.pass}</td>
              <td>{sec.counts.fail}</td>
              <td>{sec.counts.warn}</td>
              <td>{sec.counts.notAssessed}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <h3>Failed and warning controls</h3>
      {run.controlsTruncated && <p>Showing a bounded set of controls.</p>}
      <ul>
        {run.controls
          .filter(c => c.status === 'FAIL' || c.status === 'WARN')
          .map(c => (
            <li key={c.id}>
              {c.id} {c.status}: {c.text}
            </li>
          ))}
      </ul>
      <h3>Nodes</h3>
      <ul>
        {run.nodes.map(n => (
          <li key={n.name}>
            {n.name}: {n.state}
            {n.message ? ` (${n.message})` : ''}
          </li>
        ))}
      </ul>
    </InfoCard>
  );
}

export function ScanSummaryCard({
  tier,
  kind,
}: {
  tier: ComplianceTier;
  kind: 'vulnerability' | 'configuration';
}) {
  const trivy = tier.scan?.trivy;
  return (
    <InfoCard
      title={`${tier.tier} ${
        kind === 'vulnerability' ? 'vulnerabilities' : 'configuration'
      }`}
    >
      <ScanFreshness tier={tier} />
      {trivy && trivy.state === 'NotConfigured' && (
        <p>Trivy scanning is not enabled for this tier.</p>
      )}
      {trivy && trivy.state !== 'NotConfigured' && (
        <>
          <p>
            State {trivy.state}
            {trivy.reason ? `: ${trivy.reason}` : ''}. Workloads scanned:{' '}
            {coverageText(trivy.coverage)}. Scanner{' '}
            {trivy.scannerVersion || 'unknown'}, database{' '}
            {trivy.dbRepository || 'default'}; newest report{' '}
            {trivy.newestReport || 'none'}, oldest{' '}
            {trivy.oldestReport || 'none'}.
          </p>
          <SeverityTable
            caption={
              kind === 'vulnerability'
                ? `Vulnerabilities in ${trivy.images} images`
                : 'Failed configuration checks'
            }
            counts={
              kind === 'vulnerability'
                ? trivy.vulnerabilities
                : trivy.configuration
            }
          />
        </>
      )}
    </InfoCard>
  );
}

export function FindingsTable({
  page,
  kind,
}: {
  page: FindingsPage;
  kind: 'vulnerability' | 'configuration';
}) {
  return (
    <>
      {page.stale && (
        <Typography role="status" color="error">
          Findings come from a stale or missing summary and may be incomplete.
        </Typography>
      )}
      {page.truncated && (
        <p>Only the most severe findings are stored for each tier.</p>
      )}
      <table aria-label={`${kind} findings`}>
        <thead>
          <tr>
            <th>Severity</th>
            <th>ID</th>
            <th>Workload</th>
            {kind === 'vulnerability' ? (
              <>
                <th>Package</th>
                <th>Installed</th>
                <th>Fixed in</th>
                <th>Image</th>
              </>
            ) : (
              <th>Check</th>
            )}
          </tr>
        </thead>
        <tbody>
          {page.items.map((f: Finding) => (
            <tr
              key={`${f.tier}/${f.namespace}/${f.workload}/${f.id}/${f.package}/${f.digest}`}
            >
              <td>{f.severity}</td>
              <td>{f.id}</td>
              <td>
                {f.tier} {f.namespace}/{f.workload}
                {f.container ? ` (${f.container})` : ''}
              </td>
              {kind === 'vulnerability' ? (
                <>
                  <td>{f.package}</td>
                  <td>{f.installedVersion}</td>
                  <td>{f.fixedVersion || 'no fix'}</td>
                  <td>{f.digest ? `${f.image}@${f.digest}` : f.image}</td>
                </>
              ) : (
                <td>{f.title}</td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
      <p>
        {page.items.length} of {page.total} findings shown.
      </p>
    </>
  );
}

function FindingsView({
  org,
  kind,
}: {
  org: string;
  kind: 'vulnerability' | 'configuration';
}) {
  const api = useApi(aepApiRef);
  const [severity, setSeverity] = useState('');
  const [cursor, setCursor] = useState('');
  const [page, setPage] = useState<FindingsPage>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setError('');
    if (!org)
      return () => {
        active = false;
      };
    api
      .findings(org, { kind, severity, cursor })
      .then(p => active && setPage(p))
      .catch(e => {
        if (active) {
          setPage(undefined);
          setError(e.message);
        }
      });
    return () => {
      active = false;
    };
  }, [api, org, kind, severity, cursor]);
  return (
    <section>
      <TextField
        select
        label="Severity"
        value={severity}
        onChange={e => {
          setSeverity(e.target.value);
          setCursor('');
        }}
      >
        <MenuItem value="">All</MenuItem>
        {severityKeys.map(k => (
          <MenuItem key={k} value={k.toUpperCase()}>
            {k}
          </MenuItem>
        ))}
      </TextField>
      <ErrorMessage error={error} />
      {page && <FindingsTable page={page} kind={kind} />}
      {cursor && <Button onClick={() => setCursor('')}>First page</Button>}
      {page?.nextCursor && (
        <Button onClick={() => setCursor(page.nextCursor)}>Next page</Button>
      )}
    </section>
  );
}

const complianceTabs = [
  'Policies',
  'CIS',
  'Vulnerabilities',
  'Configuration',
] as const;

export function CompliancePage() {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [items, setItems] = useState<ComplianceTier[]>([]);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(false);
  const [tab, setTab] = useState(0);
  const [run, setRun] = useState<CISRun>();
  useEffect(() => {
    let active = true;
    setItems([]);
    setError('');
    setRun(undefined);
    if (!ctx.org)
      return () => {
        active = false;
      };
    const refresh = () => {
      setLoading(true);
      api
        .compliance(ctx.org)
        .then(result => {
          if (active) {
            setItems(result.items);
            setError('');
          }
        })
        .catch(e => {
          if (active) {
            setItems([]);
            setError(e.message);
          }
        })
        .finally(() => {
          if (active) setLoading(false);
        });
    };
    refresh();
    const timer = setInterval(refresh, 60000);
    return () => {
      active = false;
      clearInterval(timer);
    };
  }, [api, ctx.org]);
  const openRun = (id: string) =>
    api
      .complianceRun(ctx.org, id)
      .then(r => setRun(r.run))
      .catch(e => setError(e.message));
  return (
    <Page themeId="tool">
      <Header title="Compliance" />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <ErrorMessage error={ctx.error || error} />
        {loading && <p role="status">Loading compliance reports…</p>}
        <Tabs value={tab} onChange={(_, v) => setTab(v)}>
          {complianceTabs.map(t => (
            <Tab key={t} label={t} />
          ))}
        </Tabs>
        {tab === 0 &&
          items.map(tier => <ComplianceSummary key={tier.tier} tier={tier} />)}
        {tab === 1 && (
          <>
            {items.map(tier => (
              <CISSummary key={tier.tier} tier={tier} onOpenRun={openRun} />
            ))}
            {run && <CISRunDetails run={run} />}
          </>
        )}
        {tab === 2 && (
          <>
            {items.map(tier => (
              <ScanSummaryCard
                key={tier.tier}
                tier={tier}
                kind="vulnerability"
              />
            ))}
            <FindingsView org={ctx.org} kind="vulnerability" />
          </>
        )}
        {tab === 3 && (
          <>
            {items.map(tier => (
              <ScanSummaryCard
                key={tier.tier}
                tier={tier}
                kind="configuration"
              />
            ))}
            <FindingsView org={ctx.org} kind="configuration" />
          </>
        )}
      </Content>
    </Page>
  );
}

function costDates() {
  const to = new Date().toISOString().slice(0, 10);
  const from = new Date(Date.now() - 30 * 86400000).toISOString().slice(0, 10);
  return { from, to };
}
export function CostTable({ items }: { items: Cost[] }) {
  return (
    <>
      <table aria-label="Daily costs">
        <thead>
          <tr>
            {[
              'Date',
              'Group',
              'Project',
              'Cost',
              'Unallocated',
              'Hours sampled',
            ].map(h => (
              <th key={h}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {items.map((r, i) => (
            <tr key={`${r.day}-${r.group}-${r.project}-${r.currency}-${i}`}>
              <td>{r.day}</td>
              <td>{r.group || 'Unallocated'}</td>
              <td>{r.project}</td>
              <td>
                {r.cost.toFixed(2)} {r.currency}
              </td>
              <td>
                {r.unallocatedCost.toFixed(2)} {r.currency}
              </td>
              <td>{r.sampledHours}/24</td>
            </tr>
          ))}
        </tbody>
      </table>
      {!items.length && <p>No recorded costs for this period.</p>}
      <p>
        Provisioned capacity charges. Missing sample hours are not estimated.
        Dates are UTC; the end date is exclusive.
      </p>
    </>
  );
}
export function CostPage() {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [from, setFrom] = useState(costDates().from);
  const [to, setTo] = useState(costDates().to);
  const [group, setGroup] = useState('project');
  const [items, setItems] = useState<Cost[]>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setItems(undefined);
    setError('');
    if (ctx.org && from && to)
      api
        .costs(ctx.org, from, to, group)
        .then(r => {
          if (active) setItems(r.items);
        })
        .catch(e => {
          if (active) setError(e.message);
        });
    return () => {
      active = false;
    };
  }, [api, ctx.org, from, to, group]);
  return (
    <Page themeId="tool">
      <Header title="Costs" />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <TextField
          label="From (UTC)"
          type="date"
          value={from}
          onChange={e => setFrom(e.target.value)}
          InputLabelProps={{ shrink: true }}
        />
        <TextField
          label="To (exclusive, UTC)"
          type="date"
          value={to}
          onChange={e => setTo(e.target.value)}
          InputLabelProps={{ shrink: true }}
        />
        <TextField
          select
          label="Group by"
          value={group}
          onChange={e => setGroup(e.target.value)}
        >
          {['project', 'service', 'tier'].map(g => (
            <MenuItem key={g} value={g}>
              {g}
            </MenuItem>
          ))}
        </TextField>
        <ErrorMessage error={ctx.error || error} />
        {items ? <CostTable items={items} /> : !error && <p>Loading costs…</p>}
      </Content>
    </Page>
  );
}
export function ResourceCostCard() {
  const { entity } = useEntity();
  const api = useApi(aepApiRef);
  const a = entity.metadata.annotations ?? {};
  const org =
    a['aep.aenix.io/organization'] ?? a['openchoreo.io/namespace'] ?? '';
  const project =
    a['openchoreo.io/project'] ?? a['openchoreo.io/project-name'] ?? '';
  const name =
    a['openchoreo.io/resource'] ??
    a['openchoreo.io/resource-name'] ??
    entity.metadata.name;
  const [items, setItems] = useState<Cost[]>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setItems(undefined);
    setError('');
    const { from, to } = costDates();
    if (org && project)
      api
        .costs(org, from, to, 'service')
        .then(r => {
          if (active)
            setItems(
              r.items.filter(v => v.group === name && v.project === project),
            );
        })
        .catch(e => {
          if (active) setError(e.message);
        });
    return () => {
      active = false;
    };
  }, [api, org, project, name]);
  return (
    <InfoCard title="Resource cost · last 30 complete days">
      <ErrorMessage error={error} />
      {!org || !project ? (
        <p>Organization and project annotations are required.</p>
      ) : items ? (
        <CostTable items={items} />
      ) : (
        !error && <p>Loading costs…</p>
      )}
    </InfoCard>
  );
}

export function IntegrationLinks({
  argocdUrl,
  repositoryUrl,
}: {
  argocdUrl?: string;
  repositoryUrl?: string;
}) {
  const safe = (value?: string) => {
    try {
      const u = new URL(value ?? '');
      return u.protocol === 'https:' && !u.username && !u.password
        ? u.href
        : undefined;
    } catch {
      return undefined;
    }
  };
  const argo = safe(argocdUrl);
  const repo = safe(repositoryUrl);
  return (
    <InfoCard title="Delivery and source code">
      {argo && (
        <p>
          <a href={argo} target="_blank" rel="noopener noreferrer">
            Open Argo CD
          </a>
        </p>
      )}
      {repo && (
        <p>
          <a href={repo} target="_blank" rel="noopener noreferrer">
            Open repository
          </a>
        </p>
      )}
      {!argo && !repo && <p>No delivery links configured.</p>}
    </InfoCard>
  );
}
export function EntityIntegrationCard() {
  const { entity } = useEntity();
  const ctx = useSession();
  const a = entity.metadata.annotations ?? {};
  const organization =
    a['aep.aenix.io/organization'] ?? a['openchoreo.io/namespace'];
  const member = ctx.session?.organizations.find(o => o.name === organization);
  const repo =
    a['backstage.io/source-location']?.replace(/^url:/, '') ??
    a['aep.aenix.io/repository-url'];
  return (
    <IntegrationLinks
      argocdUrl={member?.argocdUrl}
      repositoryUrl={member ? repo ?? member.repositoryUrl : undefined}
    />
  );
}

export function AIPage({ resource }: { resource: AIResource }) {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [tier, setTier] = useState('nonprod');
  const [items, setItems] = useState<AIItem[]>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setItems(undefined);
    setError('');
    if (ctx.org)
      api
        .ai(ctx.org, resource, tier)
        .then(result => {
          if (active) setItems(result.items);
        })
        .catch(e => {
          if (active) setError(e.message);
        });
    return () => {
      active = false;
    };
  }, [api, ctx.org, resource, tier]);
  return (
    <Page themeId="tool">
      <Header title={`AI ${resource}`} />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <TextField
          select
          label="Tier"
          value={tier}
          onChange={e => setTier(e.target.value)}
        >
          <MenuItem value="nonprod">Non-production</MenuItem>
          <MenuItem value="prod">Production</MenuItem>
        </TextField>
        <ErrorMessage error={ctx.error || error} />
        {tier === 'prod' && (
          <Typography>
            Production changes require an approved change request.
          </Typography>
        )}
        {resource === 'keys' && (
          <Typography>Key material is never displayed.</Typography>
        )}
        {items?.length === 0 && <Typography>No {resource} found.</Typography>}
        {items === undefined && !error && ctx.org && (
          <Typography>Loading…</Typography>
        )}
        {items?.map(item => (
          <InfoCard key={item.metadata.name} title={item.metadata.name}>
            <Typography>
              {item.status?.phase ?? item.status?.state ?? 'Pending'}
            </Typography>
          </InfoCard>
        ))}
      </Content>
    </Page>
  );
}
