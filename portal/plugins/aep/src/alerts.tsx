import { useEffect, useState } from 'react';
import { useApi } from '@backstage/core-plugin-api';
import { Content, Header, Page, InfoCard } from '@backstage/core-components';
import { MenuItem, TextField, Typography } from '@material-ui/core';
import { aepApiRef, Alerts } from './api';
import { ErrorMessage, OrgSelect, useSession } from './components';

const stateText: Record<string, string> = {
  delivered: 'delivered',
  pending: 'queued',
  confirming: 'awaiting vendor confirmation',
  retrying: 'retrying',
  suppressed: 'held by a suppression window',
  dead: 'failed (dead letter)',
  none: 'not sent',
};

function when(value?: string) {
  return value ? new Date(value).toLocaleString() : '—';
}

// AlertsView shows destination health first, then incidents. A stale or
// missing read model is shown as unknown, never as healthy.
export function AlertsView({ alerts }: { alerts: Alerts }) {
  if (!alerts.configured) {
    return (
      <p>
        On-call delivery is not configured for this organization
        (spec.alerting).
      </p>
    );
  }
  return (
    <>
      {alerts.stale && (
        <Typography role="status" color="error">
          The alert notifier has not reported recently — delivery health is
          unknown.
        </Typography>
      )}
      {alerts.conditions
        .filter(c => c.status !== 'True')
        .map(c => (
          <Typography key={c.type} role="status" color="error">
            {c.type}: {c.reason} — {c.message}
          </Typography>
        ))}
      <InfoCard title="Destinations">
        <table aria-label="Alert destinations">
          <thead>
            <tr>
              {[
                'Destination',
                'Type',
                'Health',
                'Queued',
                'Retrying',
                'Suppressed',
                'Dead letters',
                'Last delivery',
                'Last error',
              ].map(h => (
                <th key={h}>{h}</th>
              ))}
            </tr>
          </thead>
          <tbody>
            {alerts.destinations.map(d => (
              <tr key={d.name}>
                <th scope="row">{d.name}</th>
                <td>{d.type}</td>
                <td>{d.state}</td>
                <td>{d.pending}</td>
                <td>{d.retrying}</td>
                <td>{d.suppressed}</td>
                <td>{d.deadLetters}</td>
                <td>{when(d.lastSuccessAt)}</td>
                <td>{d.lastError ?? ''}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </InfoCard>
      <InfoCard title="Incidents">
        {alerts.items.length === 0 ? (
          <p>No incidents recorded.</p>
        ) : (
          <table aria-label="Incidents">
            <thead>
              <tr>
                {[
                  'Status',
                  'Severity',
                  'Summary',
                  'Scope',
                  'Since',
                  'Delivery',
                  'Dedup key',
                ].map(h => (
                  <th key={h}>{h}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {alerts.items.map(a => (
                <tr key={a.dedupKey}>
                  <td>
                    {a.status}
                    {a.status === 'firing' && a.firing > 1
                      ? ` (${a.firing} alerts)`
                      : ''}
                  </td>
                  <td>{a.severity}</td>
                  <td>{a.summary}</td>
                  <td>
                    {Object.entries(a.labels)
                      .filter(([, v]) => v)
                      .map(([k, v]) => `${k}=${v}`)
                      .join(', ')}
                  </td>
                  <td>
                    {when(a.status === 'firing' ? a.firingSince : a.resolvedAt)}
                  </td>
                  <td>
                    <ul>
                      {Object.entries(a.deliveries)
                        .sort(([x], [y]) => x.localeCompare(y))
                        .map(([name, d]) => (
                          <li key={name}>
                            {name}: {stateText[d.state] ?? d.state}
                            {d.action ? ` (${d.action})` : ''}
                            {d.lastError ? ` — ${d.lastError}` : ''}
                          </li>
                        ))}
                    </ul>
                  </td>
                  <td>
                    <code>{a.dedupKey}</code>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        {alerts.truncated && <p>Showing the 200 most recent incidents.</p>}
      </InfoCard>
    </>
  );
}

export function AlertsPage() {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [status, setStatus] = useState<'' | 'firing' | 'resolved'>('');
  const [alerts, setAlerts] = useState<Alerts>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setAlerts(undefined);
    setError('');
    if (!ctx.org)
      return () => {
        active = false;
      };
    const refresh = () =>
      api
        .alerts(ctx.org, status || undefined)
        .then(result => {
          if (active) {
            setAlerts(result);
            setError('');
          }
        })
        .catch(e => {
          if (active) {
            setAlerts(undefined);
            setError(e.message);
          }
        });
    refresh();
    const timer = setInterval(refresh, 30000);
    return () => {
      active = false;
      clearInterval(timer);
    };
  }, [api, ctx.org, status]);
  return (
    <Page themeId="tool">
      <Header title="Alerts" />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <TextField
          select
          label="Status"
          value={status}
          onChange={e => setStatus(e.target.value as typeof status)}
        >
          <MenuItem value="">All</MenuItem>
          <MenuItem value="firing">Firing</MenuItem>
          <MenuItem value="resolved">Resolved</MenuItem>
        </TextField>
        <ErrorMessage error={ctx.error || error} />
        {alerts && <AlertsView alerts={alerts} />}
      </Content>
    </Page>
  );
}
