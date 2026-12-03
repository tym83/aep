import { useEffect, useState } from 'react';
import { useApi } from '@backstage/core-plugin-api';
import { Content, Header, Page, InfoCard } from '@backstage/core-components';
import { Typography } from '@material-ui/core';
import { aepApiRef, AuditStatus, AuditDestinationStatus } from './api';
import { ErrorMessage, OrgSelect, useSession } from './components';

const stateText: Record<AuditStatus['state'], string> = {
  notConfigured: 'Audit delivery is not configured for this organization.',
  healthy: 'Every source reports and every destination delivers.',
  degraded: 'Audit delivery needs attention: see the conditions below.',
  unknown:
    'Delivery status is unknown: the audit forwarder has not reported recently.',
};

function destinationState(d: AuditDestinationStatus) {
  if (!d.ready) return 'Not configured correctly';
  if (d.consecutiveFailures > 0)
    return `Failing (${d.lastError?.class ?? 'unknown'}${
      d.lastError?.httpStatus ? `, HTTP ${d.lastError.httpStatus}` : ''
    })`;
  if (d.backlog > 0) return `Delivering, ${d.backlog} pending`;
  return 'Delivering';
}

export function AuditSummary({ status }: { status: AuditStatus }) {
  return (
    <>
      <InfoCard title="Audit delivery">
        <Typography
          role="status"
          color={status.state === 'healthy' ? 'textPrimary' : 'error'}
        >
          {stateText[status.state]}
        </Typography>
        {status.suspended && <p>Delivery is suspended in spec.audit.</p>}
        {status.updatedAt && <p>Forwarder report: {status.updatedAt}</p>}
        {status.lastEventAt && <p>Last event: {status.lastEventAt}</p>}
        {status.queue && (
          <p>
            Queue: {status.queue.events} events,{' '}
            {Math.round(
              (100 * status.queue.bytes) /
                Math.max(status.queue.capacityBytes, 1),
            )}
            % of capacity
          </p>
        )}
        {status.conditions.length > 0 && (
          <table>
            <caption>Conditions</caption>
            <thead>
              <tr>
                <th>Condition</th>
                <th>Status</th>
                <th>Reason</th>
                <th>Message</th>
              </tr>
            </thead>
            <tbody>
              {status.conditions.map(c => (
                <tr key={c.type}>
                  <th scope="row">{c.type}</th>
                  <td>{c.current ? c.status : 'Unknown (outdated)'}</td>
                  <td>{c.reason}</td>
                  <td>{c.message}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </InfoCard>
      {status.state !== 'notConfigured' && (
        <InfoCard title="Destinations">
          {status.destinations.length === 0 ? (
            <p>No destination reported yet.</p>
          ) : (
            <table>
              <caption>Destinations</caption>
              <thead>
                <tr>
                  <th>Destination</th>
                  <th>Type</th>
                  <th>State</th>
                  <th>Last acknowledged</th>
                  <th>Delivered</th>
                  <th>Dropped</th>
                </tr>
              </thead>
              <tbody>
                {status.destinations.map(d => (
                  <tr key={d.name}>
                    <th scope="row">{d.name}</th>
                    <td>
                      {d.type}
                      {d.format ? ` (${d.format})` : ''}
                    </td>
                    <td>{destinationState(d)}</td>
                    <td>{d.lastAckAt ?? 'never'}</td>
                    <td>{d.delivered}</td>
                    <td>{d.dropped}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </InfoCard>
      )}
      {status.state !== 'notConfigured' && (
        <InfoCard title="Sources">
          {status.sources.length === 0 ? (
            <p>No source registered for the selected categories.</p>
          ) : (
            <table>
              <caption>Sources</caption>
              <thead>
                <tr>
                  <th>Source</th>
                  <th>Category</th>
                  <th>Last heartbeat</th>
                  <th>Last event</th>
                </tr>
              </thead>
              <tbody>
                {status.sources.map(s => (
                  <tr key={s.name}>
                    <th scope="row">{s.name}</th>
                    <td>{s.category}</td>
                    <td>{s.lastSeen ?? 'never seen'}</td>
                    <td>{s.lastEvent ?? 'none'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </InfoCard>
      )}
    </>
  );
}

export function AuditPage() {
  const api = useApi(aepApiRef);
  const ctx = useSession();
  const [status, setStatus] = useState<AuditStatus>();
  const [error, setError] = useState('');
  useEffect(() => {
    let active = true;
    setStatus(undefined);
    setError('');
    if (!ctx.org)
      return () => {
        active = false;
      };
    const refresh = () => {
      api
        .auditStatus(ctx.org)
        .then(result => {
          if (active) {
            setStatus(result);
            setError('');
          }
        })
        .catch(e => {
          if (active) {
            setStatus(undefined);
            setError(e.message);
          }
        });
    };
    refresh();
    const timer = setInterval(refresh, 60000);
    return () => {
      active = false;
      clearInterval(timer);
    };
  }, [api, ctx.org]);
  return (
    <Page themeId="tool">
      <Header title="Audit delivery" />
      <Content>
        <OrgSelect session={ctx.session} org={ctx.org} onChange={ctx.setOrg} />
        <ErrorMessage error={ctx.error || error} />
        {status && <AuditSummary status={status} />}
      </Content>
    </Page>
  );
}
