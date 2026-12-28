// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Api } from '../api';
import DiasporaOps from './DiasporaOps';
import type { DiasporaFXStatus, DiasporaRemittance, DiasporaSchedule, DiasporaSponsor } from './DiasporaOps';

// Wave 33 Track 4: DiasporaOps view tests — the local fetch helpers are
// mocked at the fetch layer (the view builds requests from
// api.base/tenantId/token, so we assert on the exact paths + methods).

afterEach(cleanup);

const PENDING_SPONSOR: DiasporaSponsor = {
  id: 'ds-000001', tenant_id: 't1', full_name: 'Ada Lovelace', country: 'GB',
  email: 'ada@example.uk', id_doc_ref: 'passport-1', status: 'PENDING_VERIFICATION',
  created_at: '2026-02-10T09:00:00Z',
};

const SETTLED_REMIT: DiasporaRemittance = {
  id: 'dr-000001', tenant_id: 't1', sponsor_id: 'ds-000001', link_id: 'dl-000001',
  beneficiary_rsa: 'RSA-001', currency: 'USD', amount_cents: 10000,
  fx_rate_micros: 1_500_000_000, ngn_kobo: 15_000_000,
  ledger_ref: 'diaspora:in:dr-000001', status: 'SETTLED',
  ledger_entry_id: 'le-1', created_at: '2026-02-10T12:00:00Z',
  settled_at: '2026-02-10T12:05:00Z',
};

const SCHEDULE: DiasporaSchedule = {
  id: 'dsc-000001', tenant_id: 't1', sponsor_id: 'ds-000001', link_id: 'dl-000001',
  beneficiary_rsa: 'RSA-001', currency: 'GBP', amount_cents: 20000,
  cadence: 'MONTHLY', active: true, next_run: '2026-03-01T00:00:00Z',
  created_at: '2026-02-10T12:00:00Z',
};

const FX_STATIC: DiasporaFXStatus = {
  configured: true, provider: 'static-test (NON-PRODUCTION)',
  rates: { USD_NGN: 1_500_000_000, GBP_NGN: 1_900_000_000 }, non_production: true,
};

function fakeApi(): Api {
  return { base: '', tenantId: 't1', token: 'tok' } as unknown as Api;
}

type Call = { method: string; path: string; body?: unknown };

// stubFetch installs a fetch mock driven by a path->response table; calls
// are recorded for assertions.
function stubFetch(routes: Record<string, unknown>) {
  const calls: Call[] = [];
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    const method = init?.method ?? 'GET';
    calls.push({ method, path, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const key = `${method} ${path}`;
    const hit = routes[key] ?? routes[path];
    if (hit === undefined) {
      return new Response(JSON.stringify({ error: `no stub for ${key}` }), { status: 404 });
    }
    return new Response(JSON.stringify(hit), { status: 200 });
  }));
  return calls;
}

beforeEach(() => {
  // default stub set; individual tests override via stubFetch again
});

describe('DiasporaOps view', () => {
  it('renders the FX provider status card with static rates on mount', async () => {
    stubFetch({ 'GET /api/v1/diaspora/fx-status': FX_STATIC });
    render(<DiasporaOps api={fakeApi()} />);
    await waitFor(() => expect(screen.getByTestId('fx-status-card')).toBeTruthy());
    expect(screen.getByText('NON-PRODUCTION')).toBeTruthy();
    expect(screen.getByText('USD → NGN')).toBeTruthy();
    expect(screen.getByText(/1,500\.000000/)).toBeTruthy();
    expect(screen.getByText(/Static test provider/)).toBeTruthy();
  });

  it('warns when the FX provider is unconfigured (fail-closed surface)', async () => {
    stubFetch({ 'GET /api/v1/diaspora/fx-status': { configured: false, provider: '', rates: {} } });
    render(<DiasporaOps api={fakeApi()} />);
    await waitFor(() => expect(screen.getByText(/UNAVAILABLE/)).toBeTruthy());
    expect(screen.getByText(/fails closed/)).toBeTruthy();
  });

  it('loads the sponsor queue and activates a pending sponsor', async () => {
    const activated = { ...PENDING_SPONSOR, status: 'ACTIVE' };
    const calls = stubFetch({
      'GET /api/v1/diaspora/fx-status': FX_STATIC,
      'GET /api/v1/diaspora/sponsors?status=PENDING_VERIFICATION': { sponsors: [PENDING_SPONSOR] },
      'GET /api/v1/diaspora/remittances': { remittances: [] },
      'GET /api/v1/diaspora/schedules': { schedules: [] },
      'POST /api/v1/diaspora/sponsors/ds-000001/activate': { sponsor: activated },
    });
    render(<DiasporaOps api={fakeApi()} />);
    await waitFor(() => expect(screen.getByTestId('fx-status-card')).toBeTruthy());

    fireEvent.click(screen.getByRole('button', { name: 'Load queue' }));
    await waitFor(() => expect(screen.getByText('Ada Lovelace')).toBeTruthy());
    // The filter <option> keeps the raw code; the Badge renders the officer-facing label.
    expect(screen.getAllByText('PENDING_VERIFICATION').length).toBeGreaterThan(0);
    expect(screen.getByText('Pending verification')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Activate' }));
    await waitFor(() =>
      expect(calls.some(c => c.method === 'POST' && c.path === '/api/v1/diaspora/sponsors/ds-000001/activate')).toBe(true));
    await waitFor(() => expect(screen.getByText(/now ACTIVE/)).toBeTruthy());
  });

  it('refund flow: confirm dialog posts the reversal and refreshes', async () => {
    const refunded = { ...SETTLED_REMIT, status: 'REFUNDED' };
    const calls = stubFetch({
      'GET /api/v1/diaspora/fx-status': FX_STATIC,
      'GET /api/v1/diaspora/sponsors?status=PENDING_VERIFICATION': { sponsors: [] },
      'GET /api/v1/diaspora/remittances': { remittances: [SETTLED_REMIT] },
      'GET /api/v1/diaspora/schedules': { schedules: [SCHEDULE] },
      'POST /api/v1/diaspora/remittances/dr-000001/refund': { remittance: refunded },
    });
    render(<DiasporaOps api={fakeApi()} />);
    await waitFor(() => expect(screen.getByTestId('fx-status-card')).toBeTruthy());

    fireEvent.click(screen.getByRole('button', { name: 'Load queue' }));
    await waitFor(() => expect(screen.getByText('dr-000001')).toBeTruthy());
    // The filter <option> keeps the raw code; the Badge renders the officer-facing label.
    expect(screen.getAllByText('SETTLED').length).toBeGreaterThan(0);
    expect(screen.getByText('Settled')).toBeTruthy();
    // Schedule table renders too.
    expect(screen.getByText('dsc-000001')).toBeTruthy();
    expect(screen.getByText('Monthly')).toBeTruthy();

    // Refund requires the confirm step.
    fireEvent.click(screen.getByRole('button', { name: 'Refund' }));
    expect(calls.some(c => c.path.endsWith('/refund'))).toBe(false);
    const dialog = screen.getByRole('dialog', { name: 'Confirm refund' });
    expect(dialog.textContent).toContain('REV:diaspora:in:dr-000001');

    fireEvent.click(screen.getByRole('button', { name: 'Confirm refund' }));
    await waitFor(() =>
      expect(calls.some(c => c.method === 'POST' && c.path === '/api/v1/diaspora/remittances/dr-000001/refund')).toBe(true));
    await waitFor(() => expect(screen.getByText(/Refunded dr-000001/)).toBeTruthy());
  });

  it('surfaces API errors inline', async () => {
    vi.stubGlobal('fetch', vi.fn(async () =>
      new Response(JSON.stringify({ error: 'boom' }), { status: 500 })));
    render(<DiasporaOps api={fakeApi()} />);
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy());
    expect(screen.getByRole('alert').textContent).toContain('500');
  });
});
