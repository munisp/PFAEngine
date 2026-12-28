import { describe, expect, it } from 'vitest'
import { normaliseVerificationStatus } from './api'

describe('normaliseVerificationStatus', () => {
  it('maps the member-svc reply (ekyc.sessions, kyb.businesses, triggers.open/acked)', () => {
    const v = normaliseVerificationStatus({
      member_id: 'prs-4',
      ekyc: { sessions: [{ id: 'ky-1', state: 'DOC_ANALYSIS', decision: '' }], active_session_id: 'ky-1' },
      kyb: { businesses: [{ employer_id: 'emp-1', name: 'Harbour', status: 'PENDING' }] },
      triggers: { open: [{ id: 't1', state: 'OPEN', action: 'open_ekyc_session' }], acked: [] },
      liveness: { pairing_required_above_kobo: 0, pairing_configured: false },
    }, 'prs-4')
    expect(v.kyc).toEqual({ session_id: 'ky-1', state: 'DOC_ANALYSIS', decision: undefined, case_id: undefined })
    expect(v.kyb).toHaveLength(1)
    expect(v.triggers).toHaveLength(1)
    expect(v.liveness?.pairing_required).toBe(false)
  })
  it('passes the flat shape through', () => {
    const v = normaliseVerificationStatus({ member_id: 'm', kyc: { state: 'DECIDED' }, kyb: [], triggers: [], liveness: null }, 'm')
    expect(v.kyc?.state).toBe('DECIDED')
    expect(v.triggers).toEqual([])
  })
})
