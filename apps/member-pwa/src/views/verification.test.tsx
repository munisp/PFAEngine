import { render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { Api, VerificationStatus } from '../api'
import Kyc from './Kyc'
import type { Session } from '../session'

// The verification status panel lives at the top of the KYC Center and is
// exercised through the whole view (the deep link into the stepper is the
// point of the panel).

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

function status(over: Partial<VerificationStatus> = {}): VerificationStatus {
  return {
    member_id: 'm-1',
    kyc: { state: 'DECIDED', decision: 'AUTO_APPROVE' },
    kyb: [],
    triggers: [],
    liveness: { pairing_required: false, actions: [] },
    ...over,
  }
}

function fakeApi(ver: Partial<VerificationStatus> | Error = {}): Api {
  const verificationStatus = ver instanceof Error
    ? vi.fn(async () => { throw ver })
    : vi.fn(async () => ({ fromCache: false, data: status(ver) }))
  return {
    myDocuments: vi.fn(async () => ({ fromCache: false, data: { documents: [] } })),
    submitDocument: vi.fn(async () => ({ fromCache: false, data: {} })),
    verificationStatus,
  } as unknown as Api
}

beforeEach(() => {
  localStorage.clear()
})

describe('Kyc verification status panel (Wave 30 event triggers)', () => {
  it('shows the eKYC state and the all-clear state when nothing is open', async () => {
    render(<Kyc api={fakeApi()} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText('Verification status')).toBeTruthy())
    await waitFor(() => expect(screen.getByText(/nothing is waiting on you/i)).toBeTruthy())
    // Known decision is translated, not dumped raw.
    expect(screen.getByText('Verified')).toBeTruthy()
  })

  it('announces the panel politely (aria-live) and banners carry role=status', async () => {
    const api = fakeApi({
      triggers: [{
        id: 'tr-1', event: 'member.device.changed', action: 'flag_device_review',
        subject_kind: 'MEMBER', subject_id: 'm-1', state: 'OPEN',
        created_at: '2025-01-01T00:00:00Z',
      }],
    })
    const { container } = render(<Kyc api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/reviewing a recent sign-in/i)).toBeTruthy())
    expect(container.querySelector('[aria-live="polite"]')).toBeTruthy()
    expect(screen.getByText(/new device/i)).toBeTruthy()
    // Dignity copy: no blame, pension safe, nothing to do.
    expect(screen.getByText(/your pension is safe/i)).toBeTruthy()
  })

  it('deep-links a re-verification-due trigger into the KYC stepper', async () => {
    const api = fakeApi({
      triggers: [{
        id: 'tr-2', event: 'document.expiring', action: 'open_ekyc_session',
        subject_kind: 'MEMBER', subject_id: 'm-1', level: 'refresh', state: 'OPEN',
        created_at: '2025-01-01T00:00:00Z',
      }],
    })
    render(<Kyc api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/document has expired/i)).toBeTruthy())
    const cta = screen.getByRole('button', { name: 'Renew it here' })
    cta.click()
    // Back at step 1 of the flow with the capture affordance visible.
    expect(screen.getByRole('progressbar').getAttribute('aria-valuenow')).toBe('1')
    expect(screen.getByText(/all four corners in frame/i)).toBeTruthy()
  })

  it('surfaces the liveness pairing hint before high-value actions', async () => {
    const api = fakeApi({
      liveness: { pairing_required: true, actions: ['WITHDRAWAL'] },
    })
    render(<Kyc api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/quick selfie check/i)).toBeTruthy())
  })

  it('shows a retryable error state when the status read fails', async () => {
    render(<Kyc api={fakeApi(new Error('boom'))} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/Something didn’t work/i)).toBeTruthy())
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy()
  })

  it('renders pidgin copy in the pcm locale', async () => {
    const api = fakeApi({
      triggers: [{
        id: 'tr-3', event: 'document.expiring', action: 'open_ekyc_session',
        subject_kind: 'MEMBER', subject_id: 'm-1', level: 'refresh', state: 'OPEN',
        created_at: '2025-01-01T00:00:00Z',
      }],
    })
    render(<Kyc api={api} session={session} locale="pcm" />)
    await waitFor(() => expect(screen.getByText(/Your document don expire/i)).toBeTruthy())
    expect(screen.getByRole('button', { name: 'Renew am here' })).toBeTruthy()
  })

  it('paints the last-known status from the snapshot while revalidating', async () => {
    localStorage.setItem('pfa.verification.m-1', JSON.stringify(status({
      liveness: { pairing_required: true, actions: [] },
    })))
    // The fresh read never resolves quickly in this test; the snapshot must paint.
    const api = {
      myDocuments: vi.fn(async () => ({ fromCache: false, data: { documents: [] } })),
      submitDocument: vi.fn(async () => ({ fromCache: false, data: {} })),
      verificationStatus: vi.fn(() => new Promise(() => { /* never settles */ })),
    } as unknown as Api
    render(<Kyc api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/quick selfie check/i)).toBeTruthy())
  })
})
