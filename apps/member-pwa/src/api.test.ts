import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Api, formatNaira, formatUsd, readSnapshot, writeSnapshot } from './api'

const api = new Api('http://gateway.test', 'demo-pfa')

function mockFetch(payload: unknown, status = 200) {
  return vi.fn(async () => new Response(JSON.stringify(payload), {
    status,
    headers: { 'content-type': 'application/json' },
  }))
}

describe('Wave 9 api client', () => {
  beforeEach(() => {
    localStorage.clear()
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('retirementProjection sends kobo + years as query params', async () => {
    const body = {
      sustainable_monthly_kobo: 15230000,
      depletion_age: 85,
      assumptions: { real_return_bps: 300, inflation_bps: 1500, life_expectancy_years: 85 },
      projection: [{ year: 2055, age: 60, balance_kobo: 4000000000, annual_draw_kobo: 182760000 }],
    }
    const fetchMock = mockFetch(body)
    vi.stubGlobal('fetch', fetchMock)
    const r = await api.retirementProjection('m-1', 2500000, 20)
    expect(fetchMock).toHaveBeenCalledOnce()
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit]
    expect(url).toBe('http://gateway.test/api/v1/members/m-1/retirement-projection?monthly_contrib_kobo=2500000&years=20')
    expect(init.method).toBe('GET')
    expect((init.headers as Record<string, string>)['X-Tenant-ID']).toBe('demo-pfa')
    expect(r.data.sustainable_monthly_kobo).toBe(15230000)
    expect(r.data.projection?.[0].age).toBe(60)
  })

  it('retirementView parses the one retirement view shape', async () => {
    const body = {
      rsa: { balance_kobo: 987650, fund_id: 'II', fund_name: 'Fund II' },
      fcy: { balance_cents: 120050, currency: 'USD' },
      legacy: [{ scheme: 'Legacy DB', entitlement_kobo: 45000000, note: 'pre-2004 service' }],
      nsitf_credit_kobo: 150000,
      total_kobo: 46137650,
      total_note: 'naira legs only; USD shown separately',
    }
    vi.stubGlobal('fetch', mockFetch(body))
    const r = await api.retirementView('m-1')
    expect(r.data.rsa.fund_name).toBe('Fund II')
    expect(r.data.fcy?.balance_cents).toBe(120050)
    expect(r.data.legacy?.[0].entitlement_kobo).toBe(45000000)
    expect(r.data.total_kobo).toBe(46137650)
  })

  it('retirementView tolerates a null fcy leg (non-diaspora member)', async () => {
    vi.stubGlobal('fetch', mockFetch({
      rsa: { balance_kobo: 100, fund_id: 'II', fund_name: 'Fund II' },
      fcy: null, legacy: null, nsitf_credit_kobo: 0, total_kobo: 100, total_note: '',
    }))
    const r = await api.retirementView('m-1')
    expect(r.data.fcy).toBeNull()
    expect(r.data.legacy).toBeNull()
  })

  it('transferTracking fetches the milestone timeline', async () => {
    vi.stubGlobal('fetch', mockFetch({
      transfer_id: 'tr-9',
      status: 'IN_PROGRESS',
      quarter: '2026Q1',
      etd: '2026-03-31',
      milestones: [
        { at: '2025-12-01T09:00:00Z', status: 'REQUESTED', note: 'member initiated' },
        { at: '', status: 'SETTLED', note: '' },
      ],
    }))
    const r = await api.transferTracking('tr-9')
    expect(r.data.quarter).toBe('2026Q1')
    expect(r.data.milestones).toHaveLength(2)
  })

  it('instantContribution posts member, kobo amount and rail', async () => {
    const fetchMock = mockFetch({
      reference: 'ref-123', rail: 'nip', nip_instruction: 'Pay to 0123456789 (Providus) ref ref-123',
      status: 'pending', efcc_reportable: true,
    })
    vi.stubGlobal('fetch', fetchMock)
    const r = await api.instantContribution({ member_id: 'm-1', amount_kobo: 500000000, rail: 'nip' })
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit]
    expect(url).toBe('http://gateway.test/api/v1/contributions/instant')
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body as string)).toEqual({ member_id: 'm-1', amount_kobo: 500000000, rail: 'nip' })
    expect(r.data.efcc_reportable).toBe(true)
    expect(r.data.nip_instruction).toContain('ref-123')
  })

  it('fcyBalance parses the Fund VII account view', async () => {
    vi.stubGlobal('fetch', mockFetch({
      account: {
        member_id: 'm-1', currency: 'USD',
        retirement_cents: 72000, contingent_cents: 48050, total_cents: 120050,
        source_type: 'NRNOA', nfiu_threshold_cents: 1000000,
      },
      ledger_balance_cents: 120050,
    }))
    const r = await api.fcyBalance('m-1')
    expect(r.data.account.currency).toBe('USD')
    expect(r.data.account.total_cents).toBe(120050)
    expect(r.data.account.source_type).toBe('NRNOA')
  })
})

describe('money formatting', () => {
  it('formatNaira renders integer kobo as naira', () => {
    expect(formatNaira(123456789)).toBe('₦1,234,567.89')
    expect(formatNaira(500000)).toBe('₦5,000.00')
  })

  it('formatUsd renders integer cents as dollars (never converted)', () => {
    expect(formatUsd(120050)).toBe('$1,200.50')
  })
})

describe('read snapshots (stale-while-revalidate)', () => {
  beforeEach(() => localStorage.clear())

  it('round-trips a payload through localStorage', () => {
    writeSnapshot('pfa.test', { balance_kobo: 100 })
    expect(readSnapshot<{ balance_kobo: number }>('pfa.test')).toEqual({ balance_kobo: 100 })
  })

  it('returns null for missing or corrupt snapshots', () => {
    expect(readSnapshot('pfa.missing')).toBeNull()
    localStorage.setItem('pfa.corrupt', '{not json')
    expect(readSnapshot('pfa.corrupt')).toBeNull()
  })
})
