import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { Api, EkycSession } from '../api'
import Kyc from './Kyc'
import type { Session } from '../session'

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

function ekycSession(over: Partial<EkycSession> = {}): EkycSession {
  return {
    id: 'ekyc-1',
    state: 'DOCUMENT_CAPTURE',
    document: { kind: '', confidence: 0, expired: false },
    nin_verified: false,
    bvn_verified: false,
    liveness_score: 0,
    liveness_passed: false,
    face_score: 0,
    face_matched: false,
    risk_score: 0,
    risk_flags: [],
    decision: '',
    case_id: '',
    created_at: '2025-01-01T00:00:00Z',
    ...over,
  }
}

function fakeApi(over: Partial<Record<keyof Api, unknown>> = {}): Api {
  const s = ekycSession()
  return {
    myDocuments: vi.fn(async () => ({ fromCache: false, data: { documents: [] } })),
    ekycStart: vi.fn(async () => ({ fromCache: false, data: s })),
    ekycGet: vi.fn(async () => ({ fromCache: false, data: s })),
    ekycSubmitDocument: vi.fn(async () => ({ fromCache: false, data: s })),
    ekycVerifyIdentity: vi.fn(async () => ({ fromCache: false, data: s })),
    ekycSubmitBiometric: vi.fn(async () => ({ fromCache: false, data: s })),
    ekycDecide: vi.fn(async () => ({ fromCache: false, data: ekycSession({ decision: 'AUTO_APPROVE' }) })),
    submitDocument: vi.fn(async () => ({ fromCache: false, data: {} })),
    verificationStatus: vi.fn(async () => ({
      fromCache: false,
      data: { member_id: 'm-1', kyc: null, kyb: [], triggers: [], liveness: { pairing_required: false, actions: [] } },
    })),
    ...over,
  } as unknown as Api
}

function pngFile(name = 'nin-slip.png'): File {
  return new File([new Uint8Array([137, 80, 78, 71])], name, { type: 'image/png' })
}

describe('Kyc view (eKYC stepper)', () => {
  it('renders the step rail with a real progressbar and capture affordance', async () => {
    render(<Kyc api={fakeApi()} session={session} locale="en" />)
    const bar = screen.getByRole('progressbar')
    expect(bar.getAttribute('aria-valuenow')).toBe('1')
    expect(screen.getByText('Document')).toBeTruthy()
    expect(screen.getByText('Identity')).toBeTruthy()
    expect(screen.getByText('Selfie')).toBeTruthy()
    expect(screen.getByText('Result')).toBeTruthy()
    // Honest capture copy — not a bare "choose file".
    expect(screen.getByText(/all four corners in frame/i)).toBeTruthy()
    expect(screen.getByText(/never shared/i)).toBeTruthy()
    // Document wallet loads (empty state afterwards).
    await waitFor(() => expect(screen.getByText(/Nothing here yet/)).toBeTruthy())
  })

  it('walks the four steps to a celebrated approval', async () => {
    const api = fakeApi()
    render(<Kyc api={api} session={session} locale="en" />)

    // Step 1 — document
    fireEvent.change(screen.getByLabelText(/Take a photo of it or choose a file/i), {
      target: { files: [pngFile()] },
    })
    await waitFor(() => expect(screen.getByText('nin-slip.png')).toBeTruthy())
    fireEvent.click(screen.getByRole('button', { name: 'Upload document' }))
    await waitFor(() => expect(screen.getByText(/exactly as they appear on your NIN record/i)).toBeTruthy())
    expect(api.ekycSubmitDocument).toHaveBeenCalled()

    // Step 2 — identity (inline NIN validation)
    fireEvent.change(screen.getByLabelText(/NIN/), { target: { value: '123' } })
    expect(screen.getByText(/exactly 11 digits/i)).toBeTruthy()
    fireEvent.change(screen.getByLabelText(/NIN/), { target: { value: '12345678901' } })
    fireEvent.change(screen.getByLabelText(/Date of birth/i), { target: { value: '1990-01-01' } })
    fireEvent.click(screen.getByRole('button', { name: 'Verify identity' }))
    await waitFor(() => expect(screen.getByText(/Take a selfie/i)).toBeTruthy())

    // Step 3 — selfies (wait for the thumbnail so the frame state has landed)
    fireEvent.change(screen.getByLabelText('Take a selfie'), { target: { files: [pngFile('selfie.png')] } })
    await waitFor(() => expect(screen.getByAltText('Selfie 1')).toBeTruthy())
    fireEvent.click(screen.getByRole('button', { name: 'Submit selfies' }))

    // Step 4 — auto decision, celebrated
    await waitFor(() => expect(screen.getByText(/Your identity has been verified/i)).toBeTruthy())
    expect(api.ekycDecide).toHaveBeenCalled()
    expect(screen.getByRole('progressbar').getAttribute('aria-valuenow')).toBe('4')
  })

  it('shows next steps and a way back after a rejection', async () => {
    const api = fakeApi({
      ekycDecide: vi.fn(async () => ({
        fromCache: false,
        data: ekycSession({ decision: 'REJECT', risk_flags: ['DOC_EXPIRED'] }),
      })),
    })
    render(<Kyc api={api} session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText(/Take a photo of it or choose a file/i), {
      target: { files: [pngFile()] },
    })
    await waitFor(() => expect(screen.getByText('nin-slip.png')).toBeTruthy())
    fireEvent.click(screen.getByRole('button', { name: 'Upload document' }))
    await waitFor(() => expect(screen.getByLabelText(/NIN/)).toBeTruthy())
    fireEvent.change(screen.getByLabelText(/NIN/), { target: { value: '12345678901' } })
    fireEvent.change(screen.getByLabelText(/Date of birth/i), { target: { value: '1990-01-01' } })
    fireEvent.click(screen.getByRole('button', { name: 'Verify identity' }))
    await waitFor(() => expect(screen.getByLabelText('Take a selfie')).toBeTruthy())
    fireEvent.change(screen.getByLabelText('Take a selfie'), { target: { files: [pngFile('s.png')] } })
    await waitFor(() => expect(screen.getByAltText('Selfie 1')).toBeTruthy())
    fireEvent.click(screen.getByRole('button', { name: 'Submit selfies' }))

    await waitFor(() => expect(screen.getByText(/could not verify you this time/i)).toBeTruthy())
    expect(screen.getByText(/Your pension is safe/i)).toBeTruthy()
    expect(screen.getByText('What to do next')).toBeTruthy()
    // Humanised flag, never the raw constant.
    expect(screen.getByText(/doc expired/)).toBeTruthy()
    expect(screen.queryByText(/DOC_EXPIRED/)).toBeNull()

    // "Start again" is real: it returns the member to step 1.
    fireEvent.click(screen.getByRole('button', { name: 'Start again' }))
    await waitFor(() => expect(screen.getByLabelText(/Take a photo of it or choose a file/i)).toBeTruthy())
    expect(screen.getByRole('progressbar').getAttribute('aria-valuenow')).toBe('1')
  })

  it('shows human copy (not a raw error) when the document upload fails', async () => {
    const api = fakeApi({
      ekycSubmitDocument: vi.fn(async () => { throw new TypeError('fetch failed') }),
    })
    render(<Kyc api={api} session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText(/Take a photo of it or choose a file/i), {
      target: { files: [pngFile()] },
    })
    await waitFor(() => expect(screen.getByText('nin-slip.png')).toBeTruthy())
    fireEvent.click(screen.getByRole('button', { name: 'Upload document' }))
    await waitFor(() => expect(screen.getByText(/check your connection/i)).toBeTruthy())
    expect(screen.queryByText(/TypeError|fetch failed/)).toBeNull()
  })

  it('renders the document wallet with localised status chips', async () => {
    const api = fakeApi({
      myDocuments: vi.fn(async () => ({
        fromCache: false,
        data: {
          documents: [{
            id: 'd-1', kind: 'NIN_SLIP', filename: 'nin.png', mime: 'image/png',
            size: 1234, ref: 'nin.png', sha256: '', status: 'APPROVED',
            submitted_at: '2025-01-02T00:00:00Z',
          }],
        },
      })),
    })
    render(<Kyc api={api} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText(/nin\.png/)).toBeTruthy())
    expect(screen.getByText('Accepted')).toBeTruthy()
    expect(screen.queryByText('APPROVED')).toBeNull()
  })
})
