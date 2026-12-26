import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { Api, InstantContributionResult } from '../api'
import TopUp from './TopUp'
import type { Session } from '../session'

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

function fakeApi(result: InstantContributionResult): Api {
  return {
    instantContribution: vi.fn(async () => ({ fromCache: false, data: result })),
  } as unknown as Api
}

describe('TopUp view (instant PPP top-up)', () => {
  it('renders quick chips and the three rails', () => {
    render(<TopUp api={fakeApi({ reference: 'r', rail: 'paystack', status: 'pending' })} session={session} locale="en" />)
    expect(screen.getByText('Top up my pension')).toBeTruthy()
    for (const chip of ['₦1k', '₦5k', '₦10k', '₦50k']) {
      expect(screen.getByText(chip)).toBeTruthy()
    }
    expect(screen.getByText('Card (Paystack)')).toBeTruthy()
    expect(screen.getByText('OPay')).toBeTruthy()
    expect(screen.getByText('Bank transfer (NIP)')).toBeTruthy()
  })

  it('submits the NIP rail and shows the structured instruction', async () => {
    const api = fakeApi({
      reference: 'ref-123', rail: 'nip', status: 'pending',
      nip_instruction: {
        bank_name: 'Providus Bank', bank_code: '101',
        account_number: '0123456789', account_name: 'PFAEngine Collections',
        amount_kobo: 500000, session_id: 'sess-ref-123',
      },
    })
    render(<TopUp api={api} session={session} locale="en" />)
    fireEvent.click(screen.getByText('Bank transfer (NIP)'))
    fireEvent.click(screen.getByRole('button', { name: /Top up ₦5,000\.00/ }))
    await waitFor(() => expect(screen.getByText(/0123456789/)).toBeTruthy())
    expect(screen.getByText('Providus Bank')).toBeTruthy()
    expect(screen.getByText(/sess-ref-123/)).toBeTruthy()
    expect(api.instantContribution).toHaveBeenCalledWith({
      member_id: 'm-1', amount_kobo: 500000, rail: 'nip',
    })
  })

  it('shows the EFCC note for amounts of ₦5m and above', () => {
    render(<TopUp api={fakeApi({ reference: 'r', rail: 'paystack', status: 'pending' })} session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText(/type your own amount/i), { target: { value: '5000000' } })
    expect(screen.getByText(/reported to EFCC/)).toBeTruthy()
  })

  it('shows the OPay USSD code after submitting', async () => {
    const api = fakeApi({ reference: 'r-9', rail: 'opay', status: 'pending', ussd_code: '*737*000#' })
    render(<TopUp api={api} session={session} locale="en" />)
    fireEvent.click(screen.getByText('OPay'))
    fireEvent.click(screen.getByRole('button', { name: /Top up ₦5,000\.00/ }))
    await waitFor(() => expect(screen.getByText('*737*000#')).toBeTruthy())
  })

  it('celebrates the contribution when the instruction arrives', async () => {
    const api = fakeApi({
      reference: 'r-1', rail: 'paystack', status: 'pending',
      authorization_url: 'https://pay.example/x',
    })
    render(<TopUp api={api} session={session} locale="en" />)
    fireEvent.click(screen.getByRole('button', { name: /Top up ₦5,000\.00/ }))
    await waitFor(() => expect(screen.getByText(/Your top-up is on its way/)).toBeTruthy())
    // Human failure copy, never a raw exception.
  })

  it('shows human copy (not a raw error) when the contribution fails', async () => {
    const api = {
      instantContribution: vi.fn(async () => { throw new TypeError('fetch failed') }),
    } as unknown as Api
    render(<TopUp api={api} session={session} locale="en" />)
    fireEvent.click(screen.getByRole('button', { name: /Top up ₦5,000\.00/ }))
    await waitFor(() => expect(screen.getByText(/check your connection/i)).toBeTruthy())
    expect(screen.queryByText(/TypeError|fetch failed/)).toBeNull()
  })
})
