// Plain words for codes the server sends (case types, statuses, document
// kinds), so members never see a raw code such as KYC_REVIEW.
const WORDS: Record<string, string> = {
  CLAIM: 'Claim', ENQUIRY: 'Question', COMPLAINT: 'Complaint', SERVICE_REQUEST: 'Request',
  GENERAL: 'Question', KYC_REVIEW: 'Identity document', RECORD_UPDATE: 'Record update',
  RECON_BREAK: 'Payment check', OPEN: 'Open', IN_PROGRESS: 'In progress', PENDING: 'Waiting',
  RESOLVED: 'Resolved', BOOKED: 'Booked', CHECKED_IN: 'Checked in', DONE: 'Done', CANCELLED: 'Cancelled', NO_SHOW: 'Missed', CLOSED: 'Closed', ESCALATED: 'With a senior officer',
  BIRTH_CERTIFICATE: 'birth certificate', PASSPORT_PHOTO: 'passport photo', NIN_SLIP: 'NIN slip', PINNED: 'Pinned',
  ID_CARD: 'ID card', UTILITY_BILL: 'utility bill',
  AUDITED_RSA_FUND: 'Audited fund accounts', AUDITED_COMPANY: 'Audited company accounts',
  ANNUAL_REPORT: 'Annual report', QUARTERLY_RETURN: 'Quarterly return', QUARTERLY_RETURNS: 'Quarterly returns',
}

/** plainCode turns one code into words; unknown codes are spelled out. */
export function plainCode(raw: string): string {
  if (!raw) return raw
  const w = WORDS[raw.toUpperCase()]
  if (w) return w
  if (!/^[A-Z0-9]+(_[A-Z0-9]+)*$/.test(raw)) return raw
  const s = raw.replace(/_/g, ' ').toLowerCase()
  return s.charAt(0).toUpperCase() + s.slice(1)
}

/** plainSubject rewrites codes, file names and member ids inside a sentence. */
export function plainSubject(s: string): string {
  if (!s) return s
  return s
    .replace(/^KYC document review:\s*/i, 'Identity document to check: ')
    .replace(/\s*\([^)]*\.(pdf|jpe?g|png)\)/gi, '')
    .replace(/\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b/g, (m) => { const w = plainCode(m); return /^[A-Z][a-z]/.test(w) ? w.charAt(0).toLowerCase() + w.slice(1) : w })
    .replace(/^Benefit claim prs-\d+$/i, 'My benefit claim')
}
