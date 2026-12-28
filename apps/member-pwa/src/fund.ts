// fundName turns a fund code (FUND_III) into the name members know (Fund III).
const NAMES: Record<string, string> = {
  FUND_I: 'Fund I', FUND_II: 'Fund II', FUND_III: 'Fund III', FUND_IV: 'Fund IV (retirees)',
  FUND_V: 'Fund V (micro pension)', FUND_VI: 'Fund VI (non-interest)', FUND_VII: 'Fund VII (US dollar)',
}
export function fundName(code?: string): string {
  if (!code) return ''
  return NAMES[code.toUpperCase()] ?? code.replace(/^FUND_/i, 'Fund ').replace(/_/g, ' ')
}
