import { render, screen, waitFor } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { Api, Nomination } from '../api'
import Family, { isStale } from './Family'
import type { Session } from '../session'

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

const staleNomination: Nomination = {
  id: 'n-1',
  member_id: 'm-1',
  version: 3,
  beneficiaries: [{ name: 'Bola', relationship: 'spouse', phone: '0803', share_bps: 10000 }],
  next_reconfirm_due: new Date(Date.now() - 86_400_000).toISOString(), // yesterday
  superseded: false,
}

const freshNomination: Nomination = {
  ...staleNomination,
  next_reconfirm_due: new Date(Date.now() + 300 * 86_400_000).toISOString(),
}

function fakeApi(n: Nomination): Api {
  return {
    successionGet: vi.fn(async () => ({ fromCache: false, data: n })),
    successionNominate: vi.fn(),
  } as unknown as Api
}

describe('isStale (G13 nominee staleness)', () => {
  it('flags nominations whose reconfirm date is in the past', () => {
    expect(isStale(staleNomination)).toBe(true)
    expect(isStale(freshNomination)).toBe(false)
    expect(isStale({ ...staleNomination, superseded: true })).toBe(false)
    expect(isStale({ ...staleNomination, next_reconfirm_due: 'not-a-date' })).toBe(false)
  })
})

describe('Family view staleness nudge', () => {
  it('shows the nudge banner when the nomination is stale', async () => {
    render(<Family api={fakeApi(staleNomination)} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy())
    expect(screen.getByText(/over a year old/)).toBeTruthy()
  })

  it('shows no banner for a fresh nomination', async () => {
    render(<Family api={fakeApi(freshNomination)} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/Current nomination/)).toBeTruthy())
    expect(screen.queryByRole('alert')).toBeNull()
  })
})
