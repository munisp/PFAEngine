import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import Login from './Login'

afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

function respond(status: number, body: unknown) {
  return Promise.resolve(new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } }))
}

describe('member sign-in', () => {
  it('signs in with RSA PIN + password and reads the balance with the bearer token', async () => {
    const calls: { url: string; init?: RequestInit }[] = []
    vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => {
      calls.push({ url, init })
      if (url === '/v1/login') return respond(200, { token: 'tok-1' })
      return respond(200, { member_id: 'PEN100', balance_kobo: 100 })
    }))
    const onSession = vi.fn()
    render(<Login locale="en" onSession={onSession} />)
    fireEvent.change(screen.getByLabelText('Username (member ID)'), { target: { value: ' PEN100 ' } })
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'secret' } })
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
    await waitFor(() => expect(onSession).toHaveBeenCalled())
    expect(JSON.parse(String(calls[0].init?.body))).toMatchObject({ email: 'PEN100', password: 'secret' })
    expect((calls[1].init?.headers as Record<string, string>).Authorization).toBe('Bearer tok-1')
    expect(onSession.mock.calls[0][0]).toMatchObject({ memberId: 'PEN100', token: 'tok-1', tenantId: 'demo-pfa' })
  })

  it('says plainly when the PIN and password do not match', async () => {
    vi.stubGlobal('fetch', vi.fn(() => respond(401, { error: 'bad credentials' })))
    render(<Login locale="en" onSession={vi.fn()} />)
    fireEvent.change(screen.getByLabelText('Username (member ID)'), { target: { value: 'PEN100' } })
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'nope' } })
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/did not match/))
  })

  it('opens an account by self sign-up, then signs in with the new username', async () => {
    const calls: { url: string; init?: RequestInit }[] = []
    vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => {
      calls.push({ url, init })
      if (url === '/api/v1/signup') return respond(201, { member_id: 'm-9', full_name: 'Amaka Obi', fund_id: 'FUND_II', fund_name: 'x', username: 'm-9' })
      return respond(200, { token: 'tok-2' })
    }))
    const onSession = vi.fn()
    render(<Login locale="en" onSession={onSession} />)
    fireEvent.click(screen.getByRole('button', { name: /open an rsa|open your|new/i }))
    fireEvent.change(screen.getByLabelText('Full name'), { target: { value: 'Amaka Obi' } })
    fireEvent.change(screen.getByLabelText('Date of birth'), { target: { value: '1994-03-02' } })
    fireEvent.change(screen.getByLabelText('Phone number'), { target: { value: '08030000001' } })
    fireEvent.change(screen.getByLabelText('NIN (11 digits)'), { target: { value: '70000000001' } })
    fireEvent.change(screen.getByLabelText(/Choose a password/), { target: { value: 'long-enough-1' } })
    fireEvent.change(screen.getByLabelText('Type the password again'), { target: { value: 'long-enough-1' } })
    fireEvent.click(screen.getByRole('checkbox'))
    fireEvent.click(screen.getByRole('button', { name: 'Create my account' }))
    await waitFor(() => expect(screen.getByText('m-9')).toBeTruthy())
    expect(JSON.parse(String(calls[0].init?.body))).toMatchObject({ nin: '70000000001', consent: true })
    fireEvent.click(screen.getByRole('button', { name: 'Go to my account' }))
    await waitFor(() => expect(onSession).toHaveBeenCalled())
    expect(JSON.parse(String(calls[1].init?.body))).toMatchObject({ email: 'm-9', password: 'long-enough-1' })
  })

  it('refuses a NIN that is already registered', async () => {
    vi.stubGlobal('fetch', vi.fn(() => respond(409, { error: 'ALREADY_REGISTERED' })))
    render(<Login locale="en" onSession={vi.fn()} />)
    fireEvent.click(screen.getByRole('button', { name: /open an rsa|open your|new/i }))
    fireEvent.change(screen.getByLabelText('Full name'), { target: { value: 'A' } })
    fireEvent.change(screen.getByLabelText('Date of birth'), { target: { value: '1994-03-02' } })
    fireEvent.change(screen.getByLabelText('Phone number'), { target: { value: '080' } })
    fireEvent.change(screen.getByLabelText('NIN (11 digits)'), { target: { value: '70000000001' } })
    fireEvent.change(screen.getByLabelText(/Choose a password/), { target: { value: 'long-enough-1' } })
    fireEvent.change(screen.getByLabelText('Type the password again'), { target: { value: 'long-enough-1' } })
    fireEvent.click(screen.getByRole('checkbox'))
    fireEvent.click(screen.getByRole('button', { name: 'Create my account' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/already registered/))
  })
})
