import { render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { Api } from '../api'
import Dashboard from './Dashboard'
import type { Session } from '../session'

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

function fakeApi(oneview: unknown, fcy: unknown): Api {
  return {
    balance: vi.fn(async () => ({
      fromCache: false,
      data: { member_id: 'm-1', balance_kobo: 987650, balance_naira: 9876.5 },
    })),
    statement: vi.fn(async () => ({ fromCache: false, data: null })),
    retirementView: vi.fn(async () => ({ fromCache: false, data: oneview })),
    fcyBalance: vi.fn(async () => ({ fromCache: false, data: fcy })),
  } as unknown as Api
}

const oneviewWithFcy = {
  rsa: { balance_kobo: 987650, fund_id: 'II', fund_name: 'Fund II' },
  fcy: { balance_cents: 120050, currency: 'USD' },
  legacy: [{ scheme: 'Legacy DB', entitlement_kobo: 45000000, note: 'pre-2004' }],
  nsitf_credit_kobo: 150000,
  total_kobo: 46137650,
  total_note: 'naira legs only',
}

const fcyBalance = {
  account: {
    member_id: 'm-1', currency: 'USD',
    retirement_cents: 72000, contingent_cents: 48050, total_cents: 120050,
    source_type: 'NRNOA', nfiu_threshold_cents: 1000000,
  },
  ledger_balance_cents: 120050,
}

describe('Dashboard one retirement view', () => {
  beforeEach(() => localStorage.clear())

  it('renders the All My Pension Money card with naira total and separate USD', async () => {
    render(<Dashboard api={fakeApi(oneviewWithFcy, fcyBalance)} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText('All My Pension Money')).toBeTruthy())
    expect(screen.getByText('Fund II')).toBeTruthy()
    expect(screen.getByText('Legacy DB · pre-2004')).toBeTruthy()
    expect(screen.getByText('NSITF credit')).toBeTruthy()
    expect(screen.getByText('₦461,376.50')).toBeTruthy() // total in naira
    // USD shown as dollars, never converted.
    expect(screen.getAllByText('$1,200.50').length).toBeGreaterThan(0)
    // FCY card shows the source account type + NFIU note.
    await waitFor(() => expect(screen.getByText(/NRNOA/)).toBeTruthy())
    expect(screen.getByText(/NFIU/i)).toBeTruthy()
  })

  it('hides the FCY card for members without a dollar account', async () => {
    const ov = { ...oneviewWithFcy, fcy: null, total_kobo: 46017650 }
    render(<Dashboard api={fakeApi(ov, null)} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText('All My Pension Money')).toBeTruthy())
    expect(screen.queryByText('My dollar account')).toBeNull()
  })

  it('silently hides the one-view card when the endpoint is unavailable', async () => {
    const api = {
      balance: vi.fn(async () => ({ fromCache: false, data: { member_id: 'm-1', balance_kobo: 100, balance_naira: 1 } })),
      statement: vi.fn(async () => ({ fromCache: false, data: null })),
      retirementView: vi.fn(async () => { throw new Error('404') }),
      fcyBalance: vi.fn(),
    } as unknown as Api
    render(<Dashboard api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText('₦1.00')).toBeTruthy())
    expect(screen.queryByText('All My Pension Money')).toBeNull()
  })

  it('shows a skeleton (not a spinner) while the balance is loading', () => {
    const never = () => new Promise<never>(() => {})
    const api = {
      balance: vi.fn(never),
      statement: vi.fn(never),
      retirementView: vi.fn(never),
      fcyBalance: vi.fn(never),
    } as unknown as Api
    const { container } = render(<Dashboard api={api} session={session} locale="en" />)
    expect(container.querySelector('.skel-amount')).toBeTruthy()
    expect(screen.getByRole('main').getAttribute('aria-busy')).toBe('true')
  })

  it('offers a designed error state with retry when everything fails', async () => {
    const api = {
      balance: vi.fn(async () => { throw new Error('down') }),
      statement: vi.fn(),
      retirementView: vi.fn(),
      fcyBalance: vi.fn(),
    } as unknown as Api
    render(<Dashboard api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy())
    expect(screen.getByText('Something didn’t work')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy()
  })
})
