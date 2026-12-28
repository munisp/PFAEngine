import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { Api } from '../api'
import type { Session } from '../session'
import VerifyReceipt from './VerifyReceipt'

// The proof.* i18n keys land in src/i18n.ts via the Wave-33 integration
// (that file is centrally owned); the view never panics on missing keys
// (key fallback), and this mock pins the exact English copy the merged
// messages must carry.
vi.mock('../i18n', () => ({
  t: (_locale: string, key: string): string => EN[key] ?? key,
}))

const EN: Record<string, string> = {
  'proof.title': 'Proof of pension',
  'proof.verify.title': 'Verify a contribution receipt',
  'proof.verify.entry_id': 'Entry ID',
  'proof.verify.hash': 'Receipt hash',
  'proof.verify.cta': 'Verify receipt',
  'proof.verify.valid': 'VALID — this receipt is genuine',
  'proof.verify.invalid': 'INVALID — do not trust this receipt',
  'proof.verify.not_found': 'No receipt found for that entry ID',
  'proof.verify.amount': 'Amount',
  'proof.verify.posted': 'Posted',
  'proof.verify.reference': 'Reference',
  'proof.verify.position': 'Position in chain',
  'proof.receipts.title': 'My receipts',
  'proof.receipts.empty': 'No receipts yet.',
  'proof.receipts.copy': 'Copy hash',
  'proof.receipts.copied': 'Copied',
  'proof.receipts.chain_ok': 'Receipt chain intact',
  'proof.receipts.chain_bad': 'Receipt chain broken — contact support',
  'proof.alloc.title': 'Monthly allocation',
  'proof.alloc.month': 'Month',
  'proof.alloc.load': 'Show breakdown',
  'proof.alloc.in': 'Money in',
  'proof.alloc.out': 'Money out',
  'proof.alloc.net': 'Net for the month',
  'proof.alloc.empty': 'No movements this month.',
  'proof.error': 'Something went wrong. Please try again.',
  'state.error.body': 'Something went wrong.',
}

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa', token: 'tok' }

const RECEIPT = {
  id: 1,
  tenant_id: 'demo-pfa',
  entry_id: 'le-1',
  reference: 'contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000',
  amount_kobo: 770000,
  currency: 'NGN',
  posted_at: '2026-03-10T12:00:00Z',
  receipt_hash: '4938e51681a6f5f76fb8ca6b358d8c5a59064ac4f8e0427615ed7e8beb4a5bf7',
  prev_hash: '0'.repeat(64),
  created_at: '2026-03-10T12:00:01Z',
}

const RECEIPTS_BODY = {
  member_id: 'm-1',
  receipts: [RECEIPT],
  chain: { tenant_id: 'demo-pfa', length: 1, valid: true, head_hash: RECEIPT.receipt_hash },
}

const ALLOC_BODY = {
  rsa_account_id: 'member-rsa:m-1',
  month: '2026-03',
  lines: [
    {
      entry_id: 'le-1',
      posted_at: '2026-03-10T12:00:00Z',
      description: 'Employer pension contribution — ₦7,700.00 into your RSA (recorded in the ledger)',
      amount_kobo: 770000,
      source: 'recorded',
    },
  ],
  total_in_kobo: 770000,
  total_out_kobo: 0,
  net_kobo: 770000,
  entries: 1,
}

// routeFetch dispatches the proof endpoints; anything else 404s.
function routeFetch(handlers: Record<string, { status?: number; body: unknown }>) {
  return vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    const method = init?.method ?? 'GET'
    for (const [key, h] of Object.entries(handlers)) {
      const [m, path] = key.split(' ')
      if (method === m && url.startsWith(path)) {
        return new Response(JSON.stringify(h.body), {
          status: h.status ?? 200,
          headers: { 'content-type': 'application/json' },
        })
      }
    }
    return new Response('{"error":"not found"}', { status: 404 })
  })
}

function renderView(handlers: Record<string, { status?: number; body: unknown }>) {
  vi.stubGlobal('fetch', routeFetch(handlers))
  const api = new Api('http://gateway.test', 'demo-pfa', 'tok')
  return render(<VerifyReceipt api={api} session={session} locale="en" />)
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('VerifyReceipt (proof of pension)', () => {
  it('renders the verify form and lists own receipts with copy-hash', async () => {
    renderView({ 'GET http://gateway.test/api/v1/proof/receipts': { body: RECEIPTS_BODY } })
    expect(screen.getByText('Proof of pension')).toBeTruthy()
    expect(screen.getByText('Verify a contribution receipt')).toBeTruthy()
    expect(screen.getByText('Monthly allocation')).toBeTruthy()
    await waitFor(() => expect(screen.getByText(/le-1/)).toBeTruthy())
    expect(screen.getByText('₦7,700.00')).toBeTruthy()
    expect(screen.getByText(RECEIPT.receipt_hash)).toBeTruthy()
    expect(screen.getByText('Receipt chain intact')).toBeTruthy()
    expect(screen.getByText('Copy hash')).toBeTruthy()
  })

  it('shows an empty receipt list honestly', async () => {
    renderView({
      'GET http://gateway.test/api/v1/proof/receipts': {
        body: { member_id: 'm-1', receipts: null, chain: { tenant_id: 'demo-pfa', length: 0, valid: true, head_hash: '0'.repeat(64) } },
      },
    })
    await waitFor(() => expect(screen.getByText('No receipts yet.')).toBeTruthy())
  })

  it('verifies a receipt as VALID with the receipt details', async () => {
    const fetchMock = routeFetch({
      'GET http://gateway.test/api/v1/proof/receipts': { body: RECEIPTS_BODY },
      'POST http://gateway.test/api/v1/proof/verify': {
        body: {
          entry_id: 'le-1', status: 'VALID', valid: true, position: 0,
          computed_hash: RECEIPT.receipt_hash, receipt: RECEIPT,
        },
      },
    })
    vi.stubGlobal('fetch', fetchMock)
    const api = new Api('http://gateway.test', 'demo-pfa', 'tok')
    render(<VerifyReceipt api={api} session={session} locale="en" />)

    fireEvent.change(screen.getByLabelText(/Entry ID/), { target: { value: 'le-1' } })
    fireEvent.change(screen.getByLabelText(/Receipt hash/), { target: { value: RECEIPT.receipt_hash } })
    fireEvent.click(screen.getByRole('button', { name: 'Verify receipt' }))

    await waitFor(() => expect(screen.getByText('VALID — this receipt is genuine')).toBeTruthy())
    // The amount shows in the verify card (and the receipts list).
    expect(screen.getAllByText('₦7,700.00').length).toBeGreaterThanOrEqual(1)
    // The request body carries exactly the pasted pair.
    const verifyCall = fetchMock.mock.calls.find(
      ([u, i]) => String(u).includes('/api/v1/proof/verify') && (i as RequestInit).method === 'POST',
    )
    expect(verifyCall).toBeTruthy()
    const body = JSON.parse(String((verifyCall![1] as RequestInit).body))
    expect(body).toEqual({ entry_id: 'le-1', receipt_hash: RECEIPT.receipt_hash })
  })

  it('shows INVALID for a tampered hash', async () => {
    renderView({
      'GET http://gateway.test/api/v1/proof/receipts': { body: RECEIPTS_BODY },
      'POST http://gateway.test/api/v1/proof/verify': {
        body: { entry_id: 'le-1', status: 'INVALID', valid: false, position: 0, computed_hash: 'ab'.repeat(32) },
      },
    })
    fireEvent.change(screen.getByLabelText(/Entry ID/), { target: { value: 'le-1' } })
    fireEvent.change(screen.getByLabelText(/Receipt hash/), { target: { value: 'f'.repeat(64) } })
    fireEvent.click(screen.getByRole('button', { name: 'Verify receipt' }))
    await waitFor(() => expect(screen.getByText('INVALID — do not trust this receipt')).toBeTruthy())
  })

  it('renders the monthly allocation breakdown with ₦ totals', async () => {
    renderView({
      'GET http://gateway.test/api/v1/proof/receipts': { body: RECEIPTS_BODY },
      'GET http://gateway.test/api/v1/proof/allocation': { body: ALLOC_BODY },
    })
    fireEvent.change(screen.getByLabelText('Month'), { target: { value: '2026-03' } })
    fireEvent.click(screen.getByRole('button', { name: 'Show breakdown' }))
    await waitFor(() => expect(screen.getByText(/Employer pension contribution/)).toBeTruthy())
    expect(screen.getByText('Money in')).toBeTruthy()
    expect(screen.getByText('Net for the month')).toBeTruthy()
    // total in + net render the same ₦7,700.00 (in, net) — at least two hits
    expect(screen.getAllByText('₦7,700.00').length).toBeGreaterThanOrEqual(2)
  })

  it('shows an honest error when the receipts call fails', async () => {
    renderView({
      'GET http://gateway.test/api/v1/proof/receipts': { status: 500, body: { error: 'boom' } },
    })
    await waitFor(() => expect(screen.getByText('Something went wrong. Please try again.')).toBeTruthy())
  })
})
