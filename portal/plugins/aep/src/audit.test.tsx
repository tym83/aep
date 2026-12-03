import '@testing-library/jest-dom';
import { render, screen } from '@testing-library/react';
import { AuditStatus } from './api';
import { AuditSummary } from './audit';

const base: AuditStatus = {
  organization: 'acme',
  state: 'healthy',
  stale: false,
  generation: 4,
  configGeneration: 4,
  updatedAt: '2026-12-02T12:00:15Z',
  sources: [
    {
      name: 'management-watch',
      category: 'management',
      lastSeen: '2026-12-02T12:00:01Z',
    },
    { name: 'controlplane-cp2', category: 'kubernetes' },
  ],
  queue: { events: 2, bytes: 512, capacityBytes: 1024, lastSequence: 9 },
  destinations: [
    {
      name: 'sentinel',
      type: 'syslog',
      format: 'cef',
      ready: true,
      backlog: 0,
      delivered: 9,
      dropped: 0,
      consecutiveFailures: 0,
      lastAckAt: '2026-12-02T12:00:00Z',
    },
    {
      name: 'splunk',
      type: 'splunk-hec',
      ready: true,
      backlog: 2,
      delivered: 7,
      dropped: 1,
      consecutiveFailures: 3,
      lastError: { class: 'auth', httpStatus: 403, at: '2026-12-02T12:00:00Z' },
    },
  ],
  conditions: [
    {
      type: 'AuditDeliveryHealthy',
      status: 'False',
      reason: 'DeliveryFailing',
      message: 'splunk: failing (auth)',
      observedGeneration: 3,
      current: false,
    },
  ],
};

it('renders destinations, failures and never-seen sources', () => {
  render(<AuditSummary status={{ ...base, state: 'degraded' }} />);
  expect(screen.getByRole('status')).toHaveTextContent('needs attention');
  expect(screen.getByText('Failing (auth, HTTP 403)')).toBeInTheDocument();
  expect(screen.getByText('syslog (cef)')).toBeInTheDocument();
  expect(screen.getByText('never seen')).toBeInTheDocument();
  expect(screen.getByText('Unknown (outdated)')).toBeInTheDocument();
  expect(screen.getByText(/50% of capacity/)).toBeInTheDocument();
});

it('shows unknown status as not healthy', () => {
  render(<AuditSummary status={{ ...base, state: 'unknown', stale: true }} />);
  expect(screen.getByRole('status')).toHaveTextContent('unknown');
});

it('hides tables when audit is not configured', () => {
  render(
    <AuditSummary
      status={{
        ...base,
        state: 'notConfigured',
        sources: [],
        destinations: [],
        conditions: [],
      }}
    />,
  );
  expect(screen.getByRole('status')).toHaveTextContent('not configured');
  expect(screen.queryByRole('table')).not.toBeInTheDocument();
});
