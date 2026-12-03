import '@testing-library/jest-dom';
import { render, screen } from '@testing-library/react';
import { Alerts } from './api';
import { AlertsView } from './alerts';

const alerts: Alerts = {
  organization: 'acme',
  configured: true,
  stale: false,
  updatedAt: '2026-12-02T12:00:00Z',
  conditions: [
    {
      type: 'AlertDeliveryHealthy',
      status: 'False',
      reason: 'DeadLetters',
      message: 'ops: 1 dead letters',
    },
  ],
  destinations: [
    {
      name: 'oncall',
      type: 'pagerduty',
      state: 'healthy',
      pending: 0,
      retrying: 0,
      suppressed: 0,
      deadLetters: 0,
      lastSuccessAt: '2026-12-02T12:00:00Z',
    },
    {
      name: 'ops',
      type: 'jsm',
      state: 'degraded',
      pending: 0,
      retrying: 0,
      suppressed: 0,
      deadLetters: 1,
      lastError: 'rejected (401)',
    },
  ],
  items: [
    {
      dedupKey: 'aep-acme-1234',
      route: 'prod',
      status: 'firing',
      severity: 'critical',
      summary: 'Errors above 5%',
      labels: { tier: 'prod', project: 'shop' },
      firing: 2,
      firingSince: '2026-12-02T11:55:00Z',
      updatedAt: '2026-12-02T12:00:00Z',
      deliveries: {
        oncall: { state: 'delivered', action: 'trigger' },
        ops: { state: 'dead', action: 'trigger', lastError: 'rejected (401)' },
      },
    },
  ],
  truncated: false,
};

it('shows destination health, delivery state and failing conditions', () => {
  render(<AlertsView alerts={alerts} />);
  expect(
    screen.getByText('AlertDeliveryHealthy: DeadLetters — ops: 1 dead letters'),
  ).toBeInTheDocument();
  expect(screen.getByText('degraded')).toBeInTheDocument();
  expect(screen.getByText('firing (2 alerts)')).toBeInTheDocument();
  expect(screen.getByText('oncall: delivered (trigger)')).toBeInTheDocument();
  expect(
    screen.getByText('ops: failed (dead letter) (trigger) — rejected (401)'),
  ).toBeInTheDocument();
  expect(screen.getByText('aep-acme-1234')).toBeInTheDocument();
});

it('never presents a stale read model as healthy', () => {
  render(
    <AlertsView
      alerts={{
        ...alerts,
        stale: true,
        conditions: [],
        destinations: alerts.destinations.map(d => ({
          ...d,
          state: 'unknown',
        })),
      }}
    />,
  );
  expect(screen.getByRole('status')).toHaveTextContent(
    'delivery health is unknown',
  );
  expect(screen.queryByText('healthy')).not.toBeInTheDocument();
});

it('explains an organization without on-call delivery', () => {
  render(<AlertsView alerts={{ ...alerts, configured: false }} />);
  expect(screen.getByText(/not configured/)).toBeInTheDocument();
});
