// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import UnionAdmin, { parseProspects } from './UnionAdmin';

// Wave 33 Track 2 view tests: global fetch is stubbed (the view uses
// in-file fetch helpers against the member-svc /api/v1/unions surface).

afterEach(cleanup);

const UNION = {
  id: 'cu-1', tenant_id: 't1', name: 'Balogun Market Traders', sector: 'MARKET_TRADERS',
  state: 'Lagos', lga: 'Lagos Island', admin_name: 'Iya Oloja', admin_phone: '0803',
  status: 'ACTIVE', created_at: '2026-02-01T08:00:00Z', updated_at: '2026-02-01T08:00:00Z',
};

const DASHBOARD = {
  union_id: 'cu-1', union_name: 'Balogun Market Traders', union_status: 'ACTIVE',
  members_active: 2, members_paused: 1, members_exited: 0,
  weekly_expected_kobo: 150000, attempted_kobo: 150000, collected_kobo: 150000,
  collection_rate_bps: 10000, runs_posted: 2, runs_failed: 0, runs_skipped: 1,
};

const RUNS = [
  {
    union_id: 'cu-1', week_start: '2026-02-02', member_ref: 'PEN001', amount_kobo: 50000,
    ledger_ref: 'coop:debit:cu-1:PEN001:2026-02-02', status: 'POSTED', created_at: '2026-02-02T07:00:00Z',
  },
  {
    union_id: 'cu-1', week_start: '2026-02-02', member_ref: 'PEN003', amount_kobo: 0,
    ledger_ref: 'coop:debit:cu-1:PEN003:2026-02-02', status: 'SKIPPED', reason: 'member PAUSED',
    created_at: '2026-02-02T07:00:00Z',
  },
];

type FetchHandler = (path: string, init?: RequestInit) => { status?: number; body: unknown };

function mockFetch(handler: FetchHandler) {
  const calls: { path: string; init?: RequestInit }[] = [];
  const fn = vi.fn(async (input: unknown, init?: RequestInit) => {
    const path = String(input);
    calls.push({ path, init });
    const r = handler(path, init);
    const status = r.status ?? 200;
    return {
      ok: status >= 200 && status < 300,
      status,
      json: async () => r.body,
      text: async () => (typeof r.body === 'string' ? r.body : JSON.stringify(r.body)),
    } as Response;
  });
  vi.stubGlobal('fetch', fn);
  return calls;
}

beforeEach(() => {
  // default: empty register
  mockFetch(() => ({ body: { unions: [], dashboards: [] } }));
});

afterEach(() => vi.unstubAllGlobals());

describe('parseProspects', () => {
  it('parses CSV lines and JSON arrays', () => {
    expect(parseProspects('PEN001,50000\nPEN002,100000')).toEqual([
      { member_ref: 'PEN001', weekly_amount_kobo: 50000 },
      { member_ref: 'PEN002', weekly_amount_kobo: 100000 },
    ]);
    expect(parseProspects('[{"member_ref":"PEN009","weekly_amount_kobo":25000}]')).toEqual([
      { member_ref: 'PEN009', weekly_amount_kobo: 25000 },
    ]);
    expect(parseProspects('')).toEqual([]);
  });
});

describe('UnionAdmin view', () => {
  it('renders the empty register and summary cards', async () => {
    render(<UnionAdmin />);
    await waitFor(() => expect(screen.getByText('No unions yet')).toBeTruthy());
    expect(screen.getByText('Union micropension — informal sector')).toBeTruthy();
    expect(screen.getByText('Collection rate')).toBeTruthy();
    expect(screen.getAllByText('0.0%').length).toBeGreaterThan(0);
  });

  it('creates a union and lists it', async () => {
    let unions: unknown[] = [];
    const calls = mockFetch((path, init) => {
      if (path === '/api/v1/unions' && init?.method === 'POST') {
        unions = [UNION];
        return { status: 201, body: { union: UNION } };
      }
      return { body: { unions, dashboards: [DASHBOARD] } };
    });
    render(<UnionAdmin />);
    await waitFor(() => expect(screen.getByText('No unions yet')).toBeTruthy());
    fireEvent.change(screen.getByLabelText('Union name'), { target: { value: 'Balogun Market Traders' } });
    fireEvent.change(screen.getByLabelText('State'), { target: { value: 'Lagos' } });
    fireEvent.click(screen.getByText('Create union'));
    await waitFor(() => expect(screen.getByText(/Registered union cu-1/)).toBeTruthy());
    // The register now lists the union with its aggregates.
    await waitFor(() => expect(screen.getAllByText('Balogun Market Traders').length).toBeGreaterThan(0));
    expect(screen.getByText('Lagos / Lagos Island')).toBeTruthy();
    const post = calls.find((c) => c.init?.method === 'POST');
    expect(JSON.parse(String(post?.init?.body))).toMatchObject({ name: 'Balogun Market Traders', sector: 'MARKET_TRADERS' });
  });

  it('bulk-uploads a roster and renders per-row results', async () => {
    mockFetch((path, init) => {
      if (path === '/api/v1/unions' ) return { body: { unions: [UNION], dashboards: [DASHBOARD] } };
      if (path.endsWith('/members:bulk') && init?.method === 'POST') {
        return {
          body: {
            results: [
              { member_ref: 'PEN001', status: 'ONBOARDED' },
              { member_ref: 'PEN001', status: 'DUPLICATE', reason: 'member already rostered in this union' },
              { member_ref: 'PEN404', status: 'REJECTED', reason: 'unknown or non-consenting member_ref' },
            ],
            summary: { ONBOARDED: 1, DUPLICATE: 1, REJECTED: 1 },
          },
        };
      }
      if (path.endsWith('/dashboard')) return { body: { dashboard: DASHBOARD, recent_runs: RUNS } };
      return { body: {} };
    });
    render(<UnionAdmin />);
    await waitFor(() => expect(screen.getByText('Manage')).toBeTruthy());
    fireEvent.click(screen.getByText('Manage'));
    await waitFor(() => expect(screen.getByText('Upload roster')).toBeTruthy());
    fireEvent.change(screen.getByLabelText('Bulk roster'), { target: { value: 'PEN001,50000\nPEN001,50000\nPEN404,50000' } });
    fireEvent.click(screen.getByText('Upload roster'));
    await waitFor(() => expect(screen.getByText(/1 onboarded, 1 duplicates skipped, 1 rejected/)).toBeTruthy());
    // Per-row statuses render through Badge, which humanizes codes (ui-audit convention).
    expect(screen.getByText('Onboarded')).toBeTruthy();
    expect(screen.getByText('Duplicate')).toBeTruthy();
    expect(screen.getByText('unknown or non-consenting member_ref')).toBeTruthy();
  });

  it('renders the dashboard and debit history after a run', async () => {
    mockFetch((path, init) => {
      if (path === '/api/v1/unions') return { body: { unions: [UNION], dashboards: [DASHBOARD] } };
      if (path.endsWith('/debits:run') && init?.method === 'POST') {
        return { body: { summary: { week_start: '2026-02-02', posted: 2, failed: 0, skipped: 1, collected_kobo: 150000, runs: RUNS } } };
      }
      if (path.endsWith('/dashboard')) return { body: { dashboard: DASHBOARD, recent_runs: RUNS } };
      return { body: {} };
    });
    render(<UnionAdmin />);
    await waitFor(() => expect(screen.getByText('Manage')).toBeTruthy());
    fireEvent.click(screen.getByText('Manage'));
    await waitFor(() => expect(screen.getByText('Run weekly debits')).toBeTruthy());
    // Dashboard cards render before the run (aggregate + per-union).
    expect(screen.getAllByText('100.0%').length).toBeGreaterThan(1);
    fireEvent.change(screen.getByLabelText('Week start'), { target: { value: '2026-02-02' } });
    fireEvent.click(screen.getByText('Run weekly debits'));
    await waitFor(() => expect(screen.getByText(/2 posted/)).toBeTruthy());
    // History table shows the WORM records with the deterministic refs.
    expect(screen.getByText('coop:debit:cu-1:PEN001:2026-02-02')).toBeTruthy();
    expect(screen.getByText('member PAUSED')).toBeTruthy();
  });

  it('surfaces API errors inline', async () => {
    mockFetch(() => ({ status: 503, body: { code: 'COOP_UNCONFIGURED', error: 'coop union engine not configured' } }));
    render(<UnionAdmin />);
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy());
    expect(screen.getByRole('alert').textContent).toContain('COOP_UNCONFIGURED');
  });
});
