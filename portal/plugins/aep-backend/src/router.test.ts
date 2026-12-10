import express from 'express';
import request from 'supertest';
import { createRouter } from './router';

describe('AEP proxy', () => {
  const upstream = jest.fn();
  const app = express().use(
    createRouter({
      readApiUrl: 'http://read',
      changeApiUrl: 'http://change',
      fetch: upstream,
    }),
  );
  beforeEach(() => {
    upstream.mockReset();
    upstream.mockResolvedValue(
      new Response('{"items":[]}', { status: 200, headers: { etag: '7' } }),
    );
  });
  it('requires the user token and never substitutes the Backstage credential', async () => {
    expect(
      (
        await request(app)
          .get('/v1/me')
          .set('Authorization', 'Bearer backstage')
      ).status,
    ).toBe(401);
    expect(upstream).not.toHaveBeenCalled();
  });
  it('forwards only the identity provider credential to the read API', async () => {
    const result = await request(app)
      .get('/v1/organizations/acme/services')
      .set('x-openchoreo-token', 'user-token')
      .set('Authorization', 'Bearer backstage');
    expect(result.status).toBe(200);
    expect(result.headers.etag).toBe('7');
    expect(upstream).toHaveBeenCalledWith(
      'http://read/v1/organizations/acme/services',
      expect.objectContaining({
        headers: {
          Authorization: 'Bearer user-token',
          Accept: 'application/json',
        },
        redirect: 'error',
      }),
    );
  });
  it('routes compliance to the read API and preserves organization authorization', async () => {
    upstream.mockResolvedValueOnce(
      new Response('{"error":"denied"}', { status: 403 }),
    );
    const result = await request(app)
      .get('/v1/organizations/other/compliance')
      .set('x-openchoreo-token', 'user-token');
    expect(result.status).toBe(403);
    expect(upstream).toHaveBeenCalledWith(
      'http://read/v1/organizations/other/compliance',
      expect.objectContaining({
        headers: {
          Authorization: 'Bearer user-token',
          Accept: 'application/json',
        },
      }),
    );
  });
  it('forwards only supported compliance findings filters and run ids', async () => {
    upstream.mockImplementation(async () => new Response('{"items":[]}'));
    await request(app)
      .get(
        '/v1/organizations/acme/compliance/findings?kind=vulnerability&severity=CRITICAL&cursor=50&url=http://evil',
      )
      .set('x-openchoreo-token', 'user-token');
    expect(upstream).toHaveBeenLastCalledWith(
      'http://read/v1/organizations/acme/compliance/findings?kind=vulnerability&severity=CRITICAL&cursor=50',
      expect.anything(),
    );
    await request(app)
      .get('/v1/organizations/acme/compliance/runs/nonprod-cis-20261201t100000')
      .set('x-openchoreo-token', 'user-token');
    expect(upstream).toHaveBeenLastCalledWith(
      'http://read/v1/organizations/acme/compliance/runs/nonprod-cis-20261201t100000',
      expect.anything(),
    );
    const rejected = await request(app)
      .get('/v1/organizations/acme/compliance/runs/..%2F..%2Fme')
      .set('x-openchoreo-token', 'user-token');
    expect(rejected.status).toBe(404);
  });
  it('routes audit status to the read API without query parameters', async () => {
    await request(app)
      .get('/v1/organizations/acme/audit/status?url=http://evil')
      .set('x-openchoreo-token', 'user-token');
    expect(upstream).toHaveBeenLastCalledWith(
      'http://read/v1/organizations/acme/audit/status',
      expect.anything(),
    );
  });
  it('routes alerts to the read API with only the status filter', async () => {
    await request(app)
      .get('/v1/organizations/acme/alerts?status=firing&url=http://evil')
      .set('x-openchoreo-token', 'user-token');
    expect(upstream).toHaveBeenLastCalledWith(
      'http://read/v1/organizations/acme/alerts?status=firing',
      expect.anything(),
    );
    await request(app)
      .get('/v1/organizations/acme/alerts?status=open')
      .set('x-openchoreo-token', 'user-token');
    expect(upstream).toHaveBeenLastCalledWith(
      'http://read/v1/organizations/acme/alerts',
      expect.anything(),
    );
    expect(
      (
        await request(app)
          .post('/v1/organizations/acme/alerts')
          .set('x-openchoreo-token', 'user-token')
      ).status,
    ).toBe(404);
  });
  it('preserves idempotency, optimistic locking and upstream authorization errors', async () => {
    expect(
      (
        await request(app)
          .post('/v1/changes')
          .set('x-openchoreo-token', 'token')
          .send({})
      ).status,
    ).toBe(400);
    await request(app)
      .post('/v1/changes')
      .set('x-openchoreo-token', 'token')
      .set('Idempotency-Key', 'retry-key')
      .send({ organization: 'acme' });
    expect(upstream).toHaveBeenLastCalledWith(
      'http://change/v1/changes',
      expect.objectContaining({
        headers: expect.objectContaining({ 'Idempotency-Key': 'retry-key' }),
        body: '{"organization":"acme"}',
      }),
    );
    expect(
      (
        await request(app)
          .post('/v1/changes/acme/chg-1/decision')
          .set('x-openchoreo-token', 'token')
          .send({})
      ).status,
    ).toBe(428);
    upstream.mockResolvedValue(
      new Response('{"error":"stale"}', { status: 412 }),
    );
    expect(
      (
        await request(app)
          .post('/v1/changes/acme/chg-1/decision')
          .set('x-openchoreo-token', 'token')
          .set('If-Match', '3')
          .send({ decision: 'approve' })
      ).status,
    ).toBe(412);
    expect(upstream).toHaveBeenLastCalledWith(
      'http://change/v1/changes/acme/chg-1/decision',
      expect.objectContaining({
        headers: expect.objectContaining({ 'If-Match': '3' }),
      }),
    );
    upstream.mockResolvedValue(new Response('{}', { status: 403 }));
    expect(
      (
        await request(app)
          .get('/v1/organizations/other/services')
          .set('x-openchoreo-token', 'token')
      ).status,
    ).toBe(403);
  });
  it('blocks arbitrary routes and methods; reports upstream failures without leaking tokens', async () => {
    expect((await request(app).delete('/v1/changes/acme/a')).status).toBe(404);
    expect((await request(app).get('/admin')).status).toBe(404);
    expect(upstream).not.toHaveBeenCalled();
    upstream.mockRejectedValue(new Error('secret-token'));
    const result = await request(app)
      .get('/v1/me')
      .set('x-openchoreo-token', 'secret-token');
    expect(result.status).toBe(502);
    expect(result.text).not.toContain('secret-token');
  });
});

it('forwards only supported cost query parameters', async () => {
  const upstream = jest.fn().mockResolvedValue(new Response('{"items":[]}'));
  const app = express().use(
    createRouter({
      readApiUrl: 'http://read',
      changeApiUrl: 'http://change',
      fetch: upstream,
    }),
  );
  const result = await request(app)
    .get(
      '/v1/organizations/acme/costs?from=2026-11-01&to=2026-12-01&groupBy=project&url=http://evil',
    )
    .set('x-openchoreo-token', 'user');
  expect(result.status).toBe(200);
  expect(upstream).toHaveBeenCalledWith(
    'http://read/v1/organizations/acme/costs?from=2026-11-01&to=2026-12-01&groupBy=project',
    expect.objectContaining({
      headers: expect.objectContaining({ Authorization: 'Bearer user' }),
    }),
  );
});

it('confines AI proxy routes, forwards the user token and omits key material', async () => {
  const upstream = jest.fn().mockResolvedValue(
    new Response(
      JSON.stringify({
        object: 'list', organization: 'acme', tier: 'prod', data: [
          {
            metadata: { name: 'app-key' },
            status: { phase: 'Active', key: 'status-secret' },
            key: 'secret-material',
          },
        ],
      }),
      { status: 200 },
    ),
  );
  const app = express().use(
    createRouter({
      readApiUrl: 'http://read',
      changeApiUrl: 'http://change',
      aiApiUrl: 'https://ai.example',
      fetch: upstream,
    }),
  );
  for (const resource of [
    'models',
    'endpoints',
    'keys',
    'systems',
    'evaluations',
  ]) {
    upstream.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          object: 'list', organization: 'acme', tier: 'prod', data: [{ metadata: { name: 'item' }, key: 'secret-material' }],
        }),
        { status: 200 },
      ),
    );
    const response = await request(app)
      .get(`/v1/organizations/acme/ai/${resource}?tier=prod&url=https://evil`)
      .set('x-openchoreo-token', 'user');
    expect(response.status).toBe(200);
    expect(response.text).not.toContain('secret-material');
    expect(upstream).toHaveBeenLastCalledWith(
      `https://ai.example/v1/organizations/acme/ai/${resource}?tier=prod`,
      expect.objectContaining({
        headers: { Authorization: 'Bearer user', Accept: 'application/json' },
        redirect: 'error',
      }),
    );
  }
  upstream.mockClear();
  expect(
    (
      await request(app)
        .get('/v1/organizations/acme/ai/keys/material')
        .set('x-openchoreo-token', 'user')
    ).status,
  ).toBe(404);
  expect(
    (
      await request(app)
        .post('/v1/organizations/acme/ai/keys')
        .set('x-openchoreo-token', 'user')
    ).status,
  ).toBe(404);
  expect(
    (
      await request(app)
        .get('/v1/organizations/acme/ai/models?tier=other')
        .set('x-openchoreo-token', 'user')
    ).status,
  ).toBe(400);
  expect(upstream).not.toHaveBeenCalled();
});


it('rejects foreign AI envelopes and unsafe configured origins', async () => {
  const upstream = jest.fn().mockResolvedValue(new Response(JSON.stringify({object: 'list', organization: 'other', tier: 'prod', data: []}), {status: 200}));
  for (const aiApiUrl of ['https://ai.example', 'http://ai.example', 'https://user:password@ai.example']) {
    const app = express().use(createRouter({readApiUrl: 'http://read', changeApiUrl: 'http://change', aiApiUrl, fetch: upstream}));
    const response = await request(app).get('/v1/organizations/acme/ai/models?tier=prod').set('x-openchoreo-token', 'user');
    expect(response.status).toBe(502);
  }
  expect(upstream).toHaveBeenCalledTimes(1);
});
