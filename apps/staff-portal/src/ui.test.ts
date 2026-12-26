import { describe, expect, it } from 'vitest';
import { naira } from './api';
import { humanApiErr, parseApiErr, statusTone } from './ui';

describe('parseApiErr', () => {
  it('unpacks status and the {error, code} envelope', () => {
    const e = new Error('409: {"error":"already settled for this period","code":"ALREADY_SETTLED"}');
    expect(parseApiErr(e)).toEqual({ status: 409, code: 'ALREADY_SETTLED', detail: 'already settled for this period' });
  });

  it('keeps a non-JSON body as the raw detail', () => {
    expect(parseApiErr(new Error('502: Bad Gateway'))).toEqual({ status: 502, code: '', detail: 'Bad Gateway' });
  });

  it('returns status 0 for non-HTTP errors', () => {
    expect(parseApiErr(new TypeError('fetch failed')).status).toBe(0);
  });
});

describe('humanApiErr', () => {
  it('keeps the machine code for incident reports but drops the JSON', () => {
    const out = humanApiErr(new Error('422: {"error":"reviewer must differ from computer","code":"DUAL_CONTROL"}'));
    expect(out).toBe('422 DUAL_CONTROL: reviewer must differ from computer');
    expect(out).not.toContain('{');
  });

  it('maps network failures to human copy — never a raw TypeError', () => {
    const out = humanApiErr(new TypeError('Failed to fetch'));
    expect(out).toMatch(/unreachable/i);
    expect(out).not.toMatch(/TypeError|Failed to fetch/);
  });

  it('falls back to generic copy for unknown client errors', () => {
    expect(humanApiErr(new Error('something odd'))).toMatch(/Something went wrong/);
  });
});

describe('statusTone', () => {
  it('maps the status vocabulary onto the tone scale', () => {
    expect(statusTone('APPROVED')).toBe('ok');
    expect(statusTone('MANUAL_REVIEW')).toBe('warn');
    expect(statusTone('SHORTFALL')).toBe('err');
    expect(statusTone('PARTIAL')).toBe('info');
    expect(statusTone('REVOKED')).toBe('muted');
  });

  it('is case-insensitive and defaults unknown statuses to muted', () => {
    expect(statusTone('approved')).toBe('ok');
    expect(statusTone('SOMETHING_NEW')).toBe('muted');
    expect(statusTone('')).toBe('muted');
  });
});

describe('naira', () => {
  it('formats integer kobo as naira with grouping', () => {
    expect(naira(360000000)).toBe('₦3,600,000.00');
    expect(naira(0)).toBe('₦0.00');
    expect(naira(99)).toBe('₦0.99');
  });
});
