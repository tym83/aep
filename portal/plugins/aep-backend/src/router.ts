import express from 'express';

export function createRouter(options: {
  readApiUrl: string;
  changeApiUrl: string;
  aiApiUrl?: string;
  fetch?: typeof fetch;
}) {
  const router = express.Router();
  const request = options.fetch ?? fetch;
  router.use(express.json({ limit: '64kb' }));
  // Only explicitly supported routes can reach upstream services. Never accept a URL from callers.
  router.use(async (req, res) => {
    const ai =
      req.method === 'GET' &&
      /^\/v1\/organizations\/[a-z0-9-]+\/ai\/(models|endpoints|keys|systems|evaluations)$/.test(
        req.path,
      );
    const read =
      req.method === 'GET' &&
      (/^\/v1\/me$/.test(req.path) ||
        /^\/v1\/organizations\/[a-z0-9-]+\/(services|changes|compliance|compliance\/findings|costs|alerts|audit\/status)$/.test(
          req.path,
        ) ||
        /^\/v1\/organizations\/[a-z0-9-]+\/compliance\/runs\/[a-z0-9-]+$/.test(
          req.path,
        ));
    const change =
      (req.method === 'POST' && req.path === '/v1/changes') ||
      (req.method === 'GET' &&
        /^\/v1\/changes\/[a-z0-9-]+\/[a-z0-9-]+$/.test(req.path)) ||
      (req.method === 'POST' &&
        /^\/v1\/changes\/[a-z0-9-]+\/[a-z0-9-]+\/decision$/.test(req.path));
    if (!read && !change && !ai) {
      res.status(404).json({ error: 'Unsupported AEP route' });
      return;
    }
    const token = req.header('x-openchoreo-token');
    if (!token) {
      res.status(401).json({ error: 'User identity provider token required' });
      return;
    }
    const headers: Record<string, string> = {
      Authorization: `Bearer ${token}`,
      Accept: 'application/json',
    };
    if (req.method === 'POST') {
      headers['Content-Type'] = 'application/json';
      const required = req.path.endsWith('/decision')
        ? 'If-Match'
        : 'Idempotency-Key';
      const value = req.header(required);
      if (!value) {
        res
          .status(required === 'If-Match' ? 428 : 400)
          .json({ error: `${required} required` });
        return;
      }
      headers[required] = value;
    }
    if (ai && !options.aiApiUrl) {
      res.status(503).json({ error: 'AI API is not configured' });
      return;
    }
    const aiTier = req.query.tier ?? 'nonprod';
    if (ai && aiTier !== 'nonprod' && aiTier !== 'prod') {
      res.status(400).json({ error: 'Invalid AI tier' });
      return;
    }
    res.setHeader('Cache-Control', 'no-store');
    try {
      if (ai) {
        const origin = new URL(options.aiApiUrl!);
        if (origin.protocol !== 'https:' || origin.username || origin.password || origin.search || origin.hash || (origin.pathname !== '/' && origin.pathname !== '')) throw new Error('Invalid AI origin');
      }
      const upstream = await request(
        `${(ai
          ? options.aiApiUrl!
          : read
          ? options.readApiUrl
          : options.changeApiUrl
        ).replace(/\/$/, '')}${req.path}${
          ai
            ? `?tier=${aiTier}`
            : req.path.endsWith('/costs')
            ? allowedQuery(req.query, ['from', 'to', 'groupBy'])
            : req.path.endsWith('/alerts')
            ? alertsQuery(req.query)
            : req.path.endsWith('/compliance/findings')
            ? allowedQuery(req.query, [
                'tier',
                'kind',
                'severity',
                'namespace',
                'limit',
                'cursor',
              ])
            : ''
        }`,
        {
          method: req.method,
          headers,
          body: req.method === 'POST' ? JSON.stringify(req.body) : undefined,
          redirect: 'error',
          signal: AbortSignal.timeout(15000),
        },
      );
      if (ai && upstream.ok) {
        const body = await upstream.json();
        if (
          body.object !== 'list' ||
          body.organization !== req.path.split('/')[3] ||
          body.tier !== aiTier ||
          !Array.isArray(body.data)
        ) throw new Error('Invalid AI response');
        // Project only presentation fields. Never pass key material or free-form
        // specs from an upstream response to the browser.
        res.status(upstream.status).json({
          items: body.data.map((item: any) => ({
            metadata: { name: String(item.metadata?.name ?? item.name ?? '') },
            status: {
              phase:
                typeof item.status?.phase === 'string'
                  ? item.status.phase
                  : undefined,
              state:
                typeof item.status?.state === 'string'
                  ? item.status.state
                  : req.path.endsWith('/keys')
                  ? item.revokedAt
                    ? 'Revoked'
                    : item.expiresAt && Date.parse(item.expiresAt) <= Date.now()
                    ? 'Expired'
                    : 'Active'
                  : typeof item.status?.riskClass === 'string'
                  ? item.status.riskClass
                  : undefined,
            },
          })),
        });
        return;
      }
      if (ai) {
        res
          .status(upstream.status)
          .json({ error: `AI request failed (${upstream.status})` });
        return;
      }
      const etag = upstream.headers.get('etag');
      if (etag) res.setHeader('ETag', etag);
      res
        .status(upstream.status)
        .type('application/json')
        .send(await upstream.text());
    } catch {
      res.status(502).json({ error: 'AEP upstream unavailable' });
    }
  });
  return router;
}

// Only the status filter reaches the read API.
function alertsQuery(query: express.Request['query']) {
  return query.status === 'firing' || query.status === 'resolved'
    ? `?status=${query.status}`
    : '';
}

// Forwards only the named string parameters of a read endpoint.
function allowedQuery(query: express.Request['query'], keys: string[]) {
  const values = new URLSearchParams();
  for (const key of keys) {
    if (typeof query[key] === 'string') values.set(key, query[key] as string);
  }
  return `?${values}`;
}
