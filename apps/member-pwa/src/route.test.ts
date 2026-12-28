import { describe, expect, it } from 'vitest'
import { pathFor, viewFromPath } from './route'

describe('member routes', () => {
  it('maps the dashboard to / and other views to /<view>', () => {
    expect(pathFor('dashboard')).toBe('/')
    expect(pathFor('topup')).toBe('/topup')
  })
  it('reads views back from the URL, tolerating trailing slashes', () => {
    expect(viewFromPath('/statement')).toBe('statement')
    expect(viewFromPath('/kyc/')).toBe('kyc')
    expect(viewFromPath('/')).toBe('dashboard')
  })
  it('falls back to home for unknown paths', () => {
    expect(viewFromPath('/nope')).toBe('dashboard')
  })
})
