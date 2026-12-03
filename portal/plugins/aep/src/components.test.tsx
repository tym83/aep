import '@testing-library/jest-dom';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { TestApiProvider, renderInTestApp } from '@backstage/test-utils';
import { aepApiRef, Service, serviceState } from './api';
import {
  AIPage,
  IntegrationLinks,
  RequestChange,
  ServiceSummary,
  ChangesPage,
  CostPage,
  CostTable,
} from './components';
const service: Service = {
  name: 'generated-name',
  kind: 'service',
  labels: {
    'aep.aenix.io/resource': 'orders-db',
    'aep.aenix.io/project': 'payments',
    'aep.aenix.io/environment': 'prod',
  },
  application: {
    name: 'pg-1',
    namespace: 'tenant-acme',
    consoleUrl: 'https://console.example.test/pg-1',
  },
  claim: {
    name: 'claim',
    generation: 2,
    conditions: [
      {
        type: 'Ready',
        status: 'True',
        observedGeneration: 2,
        reason: 'Reconciled',
      },
    ],
  },
};
it('renders bridge names, current claim state and console link', () => {
  render(<ServiceSummary service={service} />);
  expect(screen.getByText('orders-db · payments · prod')).toBeInTheDocument();
  expect(screen.getByText(/Ready: Reconciled/)).toBeInTheDocument();
  expect(screen.getByRole('link')).toHaveAttribute(
    'href',
    service.application.consoleUrl,
  );
  expect(
    serviceState({ ...service, claim: { ...service.claim, generation: 3 } })
      .phase,
  ).toBe('Updating');
  expect(
    serviceState({
      ...service,
      claim: {
        ...service.claim,
        conditions: [
          {
            type: 'Degraded',
            status: 'True',
            observedGeneration: 2,
            reason: 'Failed',
          },
        ],
      },
    }).phase,
  ).toBe('Degraded');
});
it('requests a change and retries with the same idempotency key after a lost response', async () => {
  Object.defineProperty(globalThis.crypto, 'randomUUID', {
    configurable: true,
    value: () => 'request-key',
  });
  const create = jest
    .fn()
    .mockRejectedValueOnce(new Error('Network lost'))
    .mockResolvedValue({ id: 'acme/chg-1' });
  await renderInTestApp(
    <TestApiProvider apis={[[aepApiRef, { create }]]}>
      <RequestChange
        organization="acme"
        target={{
          kind: 'Resource',
          name: 'orders-db',
          project: 'payments',
          environment: 'prod',
        }}
        operation="credential-rotate"
      />
    </TestApiProvider>,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Rotate password' }));
  fireEvent.change(screen.getByLabelText(/Justification/), {
    target: { value: 'Scheduled rotation' },
  });
  fireEvent.click(screen.getByRole('button', { name: 'Submit request' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Network lost');
  fireEvent.click(screen.getByRole('button', { name: 'Submit request' }));
  expect(await screen.findByRole('status')).toHaveTextContent('acme/chg-1');
  expect(create).toHaveBeenCalledTimes(2);
  expect(create.mock.calls[0]).toEqual(create.mock.calls[1]);
  expect(create.mock.calls[0][0]).toMatchObject({
    organization: 'acme',
    operation: 'credential-rotate',
    model: 'normal',
    justification: 'Scheduled rotation',
  });
});
it('does not fetch changes or expose decisions to a non-approver', async () => {
  const changes = jest.fn();
  await renderInTestApp(
    <TestApiProvider
      apis={[
        [
          aepApiRef,
          {
            session: async () => ({
              username: 'alice',
              organizations: [{ name: 'acme', roles: ['developer'] }],
            }),
            changes,
          },
        ],
      ]}
    >
      <ChangesPage />
    </TestApiProvider>,
  );
  await waitFor(() =>
    expect(
      screen.getByText('The approver role is required.'),
    ).toBeInTheDocument(),
  );
  expect(changes).not.toHaveBeenCalled();
  expect(
    screen.queryByRole('button', { name: 'Approve' }),
  ).not.toBeInTheDocument();
});
it('loads detail and clears stale decisions so the approver must re-read', async () => {
  const change = {
    metadata: { name: 'chg-1', resourceVersion: '5' },
    spec: {
      organization: 'acme',
      requester: 'alice',
      operation: 'promote',
      justification: 'Release',
      target: { kind: 'Component', name: 'api' },
    },
    status: { phase: 'Pending', approvals: [] },
  };
  const decide = jest.fn().mockRejectedValue(new Error('412 stale'));
  const api = {
    session: async () => ({
      username: 'bob',
      organizations: [{ name: 'acme', roles: ['approver'] }],
    }),
    changes: async () => ({ items: [change] }),
    change: async () => ({ request: change }),
    decide,
  };
  await renderInTestApp(
    <TestApiProvider apis={[[aepApiRef, api]]}>
      <ChangesPage />
    </TestApiProvider>,
  );
  fireEvent.click(await screen.findByRole('button', { name: 'chg-1' }));
  fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'Reload the change',
  );
  expect(decide).toHaveBeenCalledWith(change, 'approve');
  expect(
    screen.queryByRole('button', { name: 'Approve' }),
  ).not.toBeInTheDocument();
});

it('matches a Resource binding and exposes only change-request actions', async () => {
  const { EntityProvider } = await import('@backstage/plugin-catalog-react');
  const { ResourceCard } = await import('./components');
  const api = {
    session: async () => ({
      username: 'alice',
      organizations: [{ name: 'acme', roles: ['developer'] }],
    }),
    services: jest.fn().mockResolvedValue({ items: [service] }),
  };
  await renderInTestApp(
    <TestApiProvider apis={[[aepApiRef, api]]}>
      <EntityProvider
        entity={{
          apiVersion: 'backstage.io/v1alpha1',
          kind: 'Resource',
          metadata: {
            name: 'catalog-generated-id',
            annotations: {
              'openchoreo.io/namespace': 'acme',
              'openchoreo.io/project': 'payments',
              'openchoreo.io/resource': 'orders-db',
            },
          },
        }}
      >
        <ResourceCard />
      </EntityProvider>
    </TestApiProvider>,
  );
  expect(
    await screen.findByRole('button', { name: 'Restore' }),
  ).toBeInTheDocument();
  expect(
    screen.getByRole('button', { name: 'Rotate password' }),
  ).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Resize' })).toBeInTheDocument();
  expect(api.services).toHaveBeenCalledWith('acme');
});

it('shows stale compliance as unknown and renders policy counts and failures', async () => {
  const { ComplianceSummary } = await import('./components');
  render(
    <ComplianceSummary
      tier={{
        tier: 'prod',
        stale: true,
        snapshot: {
          collectedAt: '2026-11-25T00:00:00Z',
          policies: {
            'aep-prod-images': { pass: 4, fail: 1, warn: 0, error: 0, skip: 0 },
          },
          failingResources: [
            {
              policy: 'aep-prod-images',
              rule: 'digest-only',
              apiVersion: 'v1',
              kind: 'Pod',
              namespace: 'dp-prod',
              name: 'orders',
            },
          ],
          failuresTruncated: true,
        },
      }}
    />,
  );
  expect(screen.getByRole('status')).toHaveTextContent('compliance is unknown');
  expect(screen.getByRole('table')).toHaveTextContent('aep-prod-images');
  expect(screen.getByText(/Pod dp-prod\/orders/)).toBeInTheDocument();
  expect(screen.getByText(/first 50 failures/)).toBeInTheDocument();
});

it('does not show a successful compliance result before the first collection', async () => {
  const { ComplianceSummary } = await import('./components');
  render(
    <ComplianceSummary
      tier={{ tier: 'nonprod', stale: true, snapshot: null }}
    />,
  );
  expect(
    screen.getByText('Waiting for the first collection.'),
  ).toBeInTheDocument();
  expect(screen.queryByRole('table')).not.toBeInTheDocument();
});

const scanTier = {
  tier: 'nonprod',
  stale: false,
  snapshot: null,
  scanStale: false,
  scan: {
    schemaVersion: 1,
    tier: 'nonprod',
    collectedAt: '2026-12-01T10:00:00Z',
    trivy: {
      state: 'Completed',
      scannerVersion: '0.69.3',
      dbRepository: 'mirror.local/trivy-db',
      newestReport: '2026-12-01T09:00:00Z',
      coverage: { expected: 4, assessed: 3 },
      vulnerabilities: { critical: 2, high: 1, medium: 0, low: 0, unknown: 0 },
      configuration: { critical: 0, high: 0, medium: 5, low: 1, unknown: 0 },
      images: 3,
    },
    cis: {
      state: 'Completed',
      benchmark: 'cis-2.0',
      coverage: { expected: 2, assessed: 2 },
      totals: { pass: 40, fail: 2, warn: 3, info: 0, notAssessed: 4 },
      runs: [
        {
          id: 'nonprod-cis-20261201t100000',
          state: 'Completed',
          startedAt: '2026-12-01T10:00:00Z',
          completedAt: '2026-12-01T10:02:00Z',
          totals: { pass: 40, fail: 2, warn: 3, info: 0, notAssessed: 4 },
        },
      ],
    },
    exceptions: [],
    findingsTotal: 3,
    findingPages: 1,
    findingsTruncated: false,
  },
};

it('shows scan coverage, freshness and CIS runs', async () => {
  const { CISSummary, ScanSummaryCard } = await import('./components');
  const open = jest.fn();
  render(
    <>
      <CISSummary tier={scanTier} onOpenRun={open} />
      <ScanSummaryCard tier={scanTier} kind="vulnerability" />
    </>,
  );
  expect(screen.getByText(/Nodes assessed: 2 of 2/)).toBeInTheDocument();
  expect(screen.getByText(/Workloads scanned: 3 of 4/)).toBeInTheDocument();
  expect(screen.getByText(/mirror.local\/trivy-db/)).toBeInTheDocument();
  expect(
    screen.getByRole('table', { name: 'Vulnerabilities in 3 images' }),
  ).toHaveTextContent('21000');
  fireEvent.click(
    screen.getByRole('button', { name: 'nonprod-cis-20261201t100000' }),
  );
  expect(open).toHaveBeenCalledWith('nonprod-cis-20261201t100000');
});

it('treats a missing or stale scan summary as unknown', async () => {
  const { ScanSummaryCard, CISSummary } = await import('./components');
  render(
    <>
      <ScanSummaryCard
        tier={{ ...scanTier, scan: null }}
        kind="configuration"
      />
      <CISSummary
        tier={{ ...scanTier, scanStale: true }}
        onOpenRun={jest.fn()}
      />
    </>,
  );
  const statuses = screen.getAllByRole('status').map(s => s.textContent);
  expect(statuses).toContain(
    'No scan summary for nonprod yet — scan results are unknown.',
  );
  expect(statuses).toContain(
    'The nonprod scan summary is stale — scan results are unknown.',
  );
});

it('renders vulnerability findings with the fixed version and image digest', async () => {
  const { FindingsTable } = await import('./components');
  render(
    <FindingsTable
      kind="vulnerability"
      page={{
        items: [
          {
            tier: 'nonprod',
            kind: 'vulnerability',
            severity: 'CRITICAL',
            id: 'CVE-2021-36159',
            namespace: 'shop',
            workload: 'ReplicaSet/web',
            image: 'docker.io/library/alpine:3.14.0',
            digest: 'sha256:abc',
            package: 'apk-tools',
            installedVersion: '2.12.5-r1',
            fixedVersion: '2.12.6-r0',
          },
        ],
        total: 1,
        nextCursor: '',
        stale: false,
        truncated: false,
        configured: true,
      }}
    />,
  );
  const row = screen.getByRole('table', { name: 'vulnerability findings' });
  expect(row).toHaveTextContent('CVE-2021-36159');
  expect(row).toHaveTextContent('2.12.6-r0');
  expect(row).toHaveTextContent('alpine:3.14.0@sha256:abc');
});

it('renders CIS sections that are not assessed with their reason', async () => {
  const { CISRunDetails } = await import('./components');
  render(
    <CISRunDetails
      run={{
        id: 'nonprod-cis-20261201t100000',
        tier: 'nonprod',
        benchmark: 'cis-2.0',
        scannerVersion: 'v0.17.0',
        state: 'Completed',
        startedAt: '2026-12-01T10:00:00Z',
        completedAt: '2026-12-01T10:02:00Z',
        nodes: [{ name: 'worker-a', state: 'Completed' }],
        sections: [
          {
            id: '1',
            text: 'Control Plane Components',
            state: 'not-assessed',
            reason: 'hosted control plane',
            counts: { pass: 0, fail: 0, warn: 0, info: 0, notAssessed: 1 },
          },
          {
            id: '4',
            text: 'Worker Nodes',
            state: 'assessed',
            counts: { pass: 20, fail: 1, warn: 2, info: 0, notAssessed: 0 },
          },
        ],
        controls: [
          {
            id: '4.1.1',
            section: '4',
            text: 'kubelet service file permissions',
            status: 'FAIL',
            failNodes: 1,
            warnNodes: 0,
          },
        ],
        controlsTruncated: false,
        totals: { pass: 20, fail: 1, warn: 2, info: 0, notAssessed: 1 },
      }}
    />,
  );
  expect(
    screen.getByText(/Not assessed: hosted control plane/),
  ).toBeInTheDocument();
  expect(screen.getByText(/4.1.1 FAIL/)).toBeInTheDocument();
});

it('shows coverage and unallocated cost without hiding missing hours', () => {
  render(
    <CostTable
      items={[
        {
          day: '2026-11-24',
          group: 'prod',
          project: '',
          currency: 'USD',
          cost: 12.5,
          unallocatedCost: 2,
          sampledHours: 20,
        },
      ]}
    />,
  );
  expect(screen.getByText('12.50 USD')).toBeInTheDocument();
  expect(screen.getByText('2.00 USD')).toBeInTheDocument();
  expect(screen.getByText('20/24')).toBeInTheDocument();
});
it('loads organization costs and changes the grouping', async () => {
  const costs = jest.fn().mockResolvedValue({ items: [] });
  const session = jest.fn().mockResolvedValue({
    username: 'finance',
    organizations: [{ name: 'acme', roles: ['finance'] }],
  });
  await renderInTestApp(
    <TestApiProvider apis={[[aepApiRef, { costs, session }]]}>
      <CostPage />
    </TestApiProvider>,
  );
  await waitFor(() =>
    expect(costs).toHaveBeenCalledWith(
      'acme',
      expect.any(String),
      expect.any(String),
      'project',
    ),
  );
  expect(
    await screen.findByText('No recorded costs for this period.'),
  ).toBeInTheDocument();
});

test('delivery links accept HTTPS and reject credentials and script URLs', () => {
  const { rerender } = render(
    <IntegrationLinks
      argocdUrl="https://argo.example"
      repositoryUrl="https://git.example/acme/repo"
    />,
  );
  expect(screen.getByRole('link', { name: 'Open Argo CD' })).toHaveAttribute(
    'href',
    'https://argo.example/',
  );
  expect(screen.getByRole('link', { name: 'Open repository' })).toHaveAttribute(
    'rel',
    'noopener noreferrer',
  );
  rerender(
    <IntegrationLinks
      argocdUrl="javascript:alert(1)"
      repositoryUrl="https://token@git.example"
    />,
  );
  expect(screen.queryByRole('link')).not.toBeInTheDocument();
});

it('shows AI key status without material and reads the selected organization', async () => {
  const api = {
    session: jest.fn().mockResolvedValue({
      username: 'dev',
      organizations: [{ name: 'acme', roles: ['developer'] }],
    }),
    ai: jest.fn().mockResolvedValue({
      items: [
        {
          metadata: { name: 'app-key' },
          status: { phase: 'Active' },
          key: 'secret-material',
        },
      ],
    }),
  };
  await renderInTestApp(
    <TestApiProvider apis={[[aepApiRef, api]]}>
      <AIPage resource="keys" />
    </TestApiProvider>,
  );
  expect(await screen.findByText('app-key')).toBeInTheDocument();
  expect(screen.getByText('Active')).toBeInTheDocument();
  expect(screen.queryByText('secret-material')).not.toBeInTheDocument();
  expect(api.ai).toHaveBeenCalledWith('acme', 'keys', 'nonprod');
});
