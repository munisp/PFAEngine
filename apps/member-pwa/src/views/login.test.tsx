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
    fireEvent.change(screen.getByLabelText('RSA PIN'), { target: { value: ' PEN100 ' } })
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
    fireEvent.change(screen.getByLabelText('RSA PIN'), { target: { value: 'PEN100' } })
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'nope' } })
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/did not match/))
  })
})
