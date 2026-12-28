import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import Advisor from './Advisor'
import type { Session } from '../session'

const session: Session = {
  memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa', token: 'tok-1',
}

function mockFetchOnce(status: number, body: unknown): void {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify(body), {
    status, headers: { 'Content-Type': 'application/json' },
  })))
}

afterEach(() => { vi.unstubAllGlobals() })

describe('Advisor view (voice-first pension advisor)', () => {
  it('renders the chat shell, language picker and empty state', () => {
    render(<Advisor session={session} locale="en" />)
    expect(screen.getByText('Pension advisor')).toBeTruthy()
    expect(screen.getByLabelText('Advisor language')).toBeTruthy()
    expect(screen.getByText(/Ask me about your balance/)).toBeTruthy()
    expect(screen.getByRole('log')).toBeTruthy()
  })

  it('sends a message and renders the advisor reply', async () => {
    mockFetchOnce(200, {
      reply_text: 'Your RSA balance na ₦70,000.00.', intent: 'balance_inquiry', lang: 'pcm',
    })
    render(<Advisor session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'wetin dey my account?' } })
    fireEvent.click(screen.getByText('Send'))
    await waitFor(() => expect(screen.getByText('Your RSA balance na ₦70,000.00.')).toBeTruthy())
    expect(screen.getByText('wetin dey my account?')).toBeTruthy()
    const fetchMock = fetch as unknown as ReturnType<typeof vi.fn>
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/advisor/chat', expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ member_id: 'm-1', text: 'wetin dey my account?', lang: 'en' }),
    }))
    const headers = (fetchMock.mock.calls[0][1] as RequestInit).headers as Record<string, string>
    expect(headers['X-Tenant-ID']).toBe('demo-pfa')
    expect(headers.Authorization).toBe('Bearer tok-1')
  })

  it('switches the reply language hint', async () => {
    mockFetchOnce(200, { reply_text: 'Bálàńsì àkáǹtì RSA rẹ ni ₦70,000.00.', intent: 'balance_inquiry', lang: 'yo' })
    render(<Advisor session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText('Advisor language'), { target: { value: 'yo' } })
    fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'balance' } })
    fireEvent.click(screen.getByText('Send'))
    await waitFor(() => expect(screen.getByText(/Bálàńsì/)).toBeTruthy())
    const fetchMock = fetch as unknown as ReturnType<typeof vi.fn>
    expect(fetchMock.mock.calls[0][1]).toMatchObject({
      body: JSON.stringify({ member_id: 'm-1', text: 'balance', lang: 'yo' }),
    })
  })

  it('shows an error state when the request fails', async () => {
    mockFetchOnce(500, { error: { code: 'ADVISOR_REJECTED', message: 'boom' } })
    render(<Advisor session={session} locale="en" />)
    fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'balance' } })
    fireEvent.click(screen.getByText('Send'))
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy())
    expect(screen.getByRole('alert').textContent).toMatch(/something went wrong/i)
  })
})
