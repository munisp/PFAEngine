import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { Api } from '../api'
import Transfers from './Transfers'
import type { Session } from '../session'

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

function fakeApi(): Api {
  return {
    transferTracking: vi.fn(async () => ({
      fromCache: false,
      data: {
        transfer_id: 'tr-9',
        status: 'IN_PROGRESS',
        quarter: '2026Q1',
        etd: new Date(Date.now() + 45 * 86_400_000).toISOString(),
        milestones: [
          { at: '2025-12-01T09:00:00Z', status: 'REQUESTED', note: 'member initiated' },
          { at: '2025-12-20T09:00:00Z', status: 'LEGACY_VERIFIED', note: '' },
          // Go zero-time — the milestone is still pending.
          { at: '0001-01-01T00:00:00Z', status: 'SETTLED', note: '' },
        ],
      },
    })),
  } as unknown as Api
}

describe('Transfers view (tracking timeline)', () => {
  beforeEach(() => localStorage.clear())

  it('loads the timeline with quarter, ETD countdown and milestones', async () => {
    const api = fakeApi()
    render(<Transfers api={api} session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText('Transfer reference'), { target: { value: 'tr-9' } })
    fireEvent.click(screen.getByRole('button', { name: 'Track it' }))
    await waitFor(() => expect(screen.getByText('IN_PROGRESS')).toBeTruthy())
    expect(screen.getByText('2026Q1')).toBeTruthy()
    expect(screen.getByText(/days left/)).toBeTruthy()
    expect(screen.getByText('REQUESTED')).toBeTruthy()
    expect(screen.getByText('LEGACY_VERIFIED')).toBeTruthy()
    expect(screen.getByText('SETTLED')).toBeTruthy()
    // Zero-time milestone renders as pending, not a date in year 1.
    expect(screen.getByText(/pending/)).toBeTruthy()
    expect(api.transferTracking).toHaveBeenCalledWith('tr-9')
  })

  it('auto-loads a remembered transfer id', async () => {
    localStorage.setItem('pfa.transfer.m-1', 'tr-9')
    render(<Transfers api={fakeApi()} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText('IN_PROGRESS')).toBeTruthy())
  })

  it('paints the last snapshot instantly, then revalidates (SWR)', async () => {
    localStorage.setItem('pfa.transfer.tracking.m-1.tr-9', JSON.stringify({
      transfer_id: 'tr-9', status: 'STALE_STATUS', quarter: '2025Q4',
      etd: new Date(Date.now() + 10 * 86_400_000).toISOString(), milestones: [],
    }))
    const api = fakeApi()
    render(<Transfers api={api} session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText('Transfer reference'), { target: { value: 'tr-9' } })
    fireEvent.click(screen.getByRole('button', { name: 'Track it' }))
    // Snapshot paints immediately…
    expect(screen.getByText('STALE_STATUS')).toBeTruthy()
    // …then the fresh payload replaces it.
    await waitFor(() => expect(screen.getByText('IN_PROGRESS')).toBeTruthy())
    expect(screen.queryByText('STALE_STATUS')).toBeNull()
  })

  it('keeps the snapshot visible when the network fails', async () => {
    localStorage.setItem('pfa.transfer.tracking.m-1.tr-9', JSON.stringify({
      transfer_id: 'tr-9', status: 'STALE_STATUS', quarter: '2025Q4',
      etd: new Date(Date.now() + 10 * 86_400_000).toISOString(), milestones: [],
    }))
    const api = {
      transferTracking: vi.fn(async () => { throw new Error('offline') }),
    } as unknown as Api
    render(<Transfers api={api} session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText('Transfer reference'), { target: { value: 'tr-9' } })
    fireEvent.click(screen.getByRole('button', { name: 'Track it' }))
    await waitFor(() => expect(screen.getByText(/could not find/)).toBeTruthy())
    expect(screen.getByText('STALE_STATUS')).toBeTruthy()
  })
})
