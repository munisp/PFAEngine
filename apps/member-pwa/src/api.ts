// Typed API client for the member PWA — tenant-scoped (X-Tenant-ID, §6),
// talking to cmd/member-svc (/api/v1/*).

export interface SignUpRequest {
  full_name: string; dob: string; phone: string; email?: string; nin: string; password: string; consent: boolean;
}
export interface SignUpResponse { member_id: string; full_name: string; fund_id: string; fund_name: string; username: string }
export interface OnboardRequest {
  full_name: string;
  dob: string;
  phone: string;
  email: string;
  nin: string;
  bvn?: string;
}

export interface OnboardResponse {
  member_id: string;
  full_name: string;
  nin_verified: boolean;
  bvn_verified: boolean;
  duplicate_of?: string;
}

export interface BalanceResponse {
  member_id: string;
  balance_kobo: number;
  balance_naira: number;
}

export interface StatementTxn {
  date: string;
  description: string;
  amount_kobo: number;
  balance_kobo: number;
}

export interface StatementHolding {
  fund_id: string;
  units: number;
}

export interface StatementPayload {
  id: string;
  tenant_id: string;
  rsa_id: string;
  member_name: string;
  rsa_pin: string;
  period: string;
  opening_kobo: number;
  closing_kobo: number;
  holdings: StatementHolding[] | null;
  transactions: StatementTxn[] | null;
  verify_code: string;
  generated_at: string;
}

export interface VerifyRequest {
  rsa_id: string;
  period: string;
  closing_kobo: number;
  code: string;
}

export interface VerifyResponse {
  valid: boolean;
}

// AliveProof is the I-Am-Alive liveness submission. It matches the
// member-svc submitAlive contract (cmd/member-svc/main.go): selfie_ref is
// the captured image (data URL) handed to the KYC liveness facade, and
// explicit consent is required (NDPA, FR-106).
export interface AliveProof {
  selfie_ref: string;
  consent: boolean;
}

/** ApiResult carries the payload plus whether the SW served it from cache. */
export interface ApiResult<T> {
  data: T;
  fromCache: boolean;
}

export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

/**
 * Snapshot layer for read views (stale-while-revalidate). The service
 * worker already caches /api GETs in CacheStorage; these helpers persist
 * the last successful *parsed* payload in localStorage so a view can paint
 * last-known data instantly and revalidate in the background. Keys must be
 * member-scoped (e.g. `pfa.transfer.tracking.${memberId}`). All failures
 * are silent — snapshots are a nicety, never a source of truth.
 */
export function readSnapshot<T>(key: string): T | null {
  try {
    const raw = localStorage.getItem(key);
    return raw ? (JSON.parse(raw) as T) : null;
  } catch {
    return null;
  }
}

export function writeSnapshot<T>(key: string, data: T): void {
  try {
    localStorage.setItem(key, JSON.stringify(data));
  } catch {
    // storage full / unavailable — non-fatal
  }
}

export class Api {
  base: string;
  tenantId: string;
  token?: string;
  constructor(base: string, tenantId: string, token?: string) {
    this.base = base;
    this.tenantId = tenantId;
    this.token = token;
  }
  private headers(): Record<string, string> {
    return {
      'Content-Type': 'application/json',
      'X-Tenant-ID': this.tenantId,
      ...(this.token ? { Authorization: `Bearer ${this.token}` } : {}),
    };
  }
  /** Member sign-in through identity-svc (the same /v1/login the staff
      portal uses). The member's account username is their RSA PIN, so the
      token's actor is the PIN. Returns the bearer token. */
  async signIn(rsaPin: string, password: string): Promise<string> {
    const res = await fetch(this.base + '/v1/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Tenant-ID': this.tenantId },
      body: JSON.stringify({ email: rsaPin, password, totp: '' }),
    });
    if (!res.ok) throw new ApiError(res.status, await res.text());
    const data = (await res.json()) as { token: string };
    return data.token;
  }
  async req<T>(method: string, path: string, body?: unknown): Promise<ApiResult<T>> {
    const res = await fetch(this.base + path, {
      method,
      headers: this.headers(),
      body: body ? JSON.stringify(body) : undefined,
    });
    const fromCache = res.headers.get('x-pwa-cache') === 'hit';
    if (!res.ok) {
      // Expired or refused session: the shell signs the member out with a
      // plain message instead of every screen failing on its own.
      if (res.status === 401 && this.token && typeof window !== 'undefined') {
        window.dispatchEvent(new Event('pfa:session-ended'));
      }
      throw new ApiError(res.status, await res.text());
    }
    const data = (await res.json()) as T;
    return { data, fromCache };
  }
  /** Public self sign-up: NIN checked, pension account opened by age,
      member-only sign-in created with the password the member chose. */
  async signUp(input: SignUpRequest): Promise<SignUpResponse> {
    const res = await fetch(this.base + '/api/v1/signup', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(input),
    });
    if (!res.ok) throw new ApiError(res.status, await res.text());
    return (await res.json()) as SignUpResponse;
  }
  onboard(input: OnboardRequest) {
    return this.req<OnboardResponse>('POST', '/api/v1/members', input);
  }
  balance(memberId: string) {
    return this.req<BalanceResponse>('GET', `/api/v1/members/${memberId}/balance`);
  }
  statement(memberId: string, period?: string) {
    const q = period ? `?period=${encodeURIComponent(period)}` : '';
    return this.req<StatementPayload>('GET', `/api/v1/members/${memberId}/statement${q}`);
  }
  verifyStatement(input: VerifyRequest) {
    return this.req<VerifyResponse>('POST', '/api/v1/statements/verify', input);
  }
  submitAliveProof(memberId: string, proof: AliveProof) {
    return this.req<{ status: string; next_due?: string; retries_left?: number }>('POST', `/api/v1/members/${memberId}/alive`, proof);
  }

  // ---- Tranche 19: innovation engines ----
  advisoryProject(input: { balance_kobo: number; monthly_contrib_kobo: number; years_to_retire: number; annual_return_bps: number; salary_kobo: number; replacement_bps: number }) {
    return this.req<AdvisoryProjection>('POST', '/api/v1/advisory/project', input);
  }
  escalationRules(memberId: string) {
    return this.req<{ rules: EscalationRule[] }>('GET', `/api/v1/escalation/rules?member_id=${encodeURIComponent(memberId)}`);
  }
  escalationEnrol(input: { member_id: string; base_rate_bps: number; step_bps: number; max_bps: number }) {
    return this.req<EscalationRule>('POST', '/api/v1/escalation/rules', input);
  }
  escalationOptOut(input: { member_id: string; reason: string }) {
    return this.req<{ ok: boolean }>('POST', '/api/v1/escalation/optout', input);
  }
  roundupWallet(memberId: string) {
    return this.req<{ wallet: RoundupWallet; sweeps: unknown[] }>('GET', `/api/v1/roundup/wallets?member_id=${encodeURIComponent(memberId)}`);
  }
  roundupOpen(input: { member_id: string; step_kobo: number; monthly_cap_kobo: number }) {
    return this.req<RoundupWallet>('POST', '/api/v1/roundup/wallets', input);
  }
  glidepathGet(memberId: string) {
    return this.req<{ member: GlidepathMember; switches: GlidepathSwitch[] }>('GET', `/api/v1/glidepath/members?member_id=${encodeURIComponent(memberId)}`);
  }
  glidepathRegister(input: { member_id: string; age_years: number; retired: boolean; aggressive: boolean }) {
    return this.req<GlidepathMember>('POST', '/api/v1/glidepath/members', input);
  }
  glidepathElect(input: { member_id: string; fund: string }) {
    return this.req<GlidepathSwitch>('POST', '/api/v1/glidepath/elect', input);
  }
  mortgageApply(input: { member_id: string; rsa_balance_kobo: number; amount_kobo: number; lender_ref: string; employed: boolean }) {
    return this.req<MortgageApplication>('POST', '/api/v1/mortgage/applications', input);
  }
  mortgageList(memberId: string) {
    return this.req<{ applications: MortgageApplication[] }>('GET', `/api/v1/mortgage/applications?member_id=${encodeURIComponent(memberId)}`);
  }
  claimsOpen(rsaId: string) {
    return this.req<ClaimsPack>('POST', '/api/v1/claimsfast/packs', { rsa_id: rsaId });
  }
  claimsComplete(rsaId: string, item: string) {
    return this.req<ClaimsPack>('POST', '/api/v1/claimsfast/complete', { rsa_id: rsaId, item });
  }
  successionGet(memberId: string) {
    return this.req<Nomination>('GET', `/api/v1/succession/nominations?member_id=${encodeURIComponent(memberId)}`);
  }
  successionNominate(input: { member_id: string; beneficiaries: Beneficiary[] }) {
    return this.req<Nomination>('POST', '/api/v1/succession/nominations', input);
  }
  literacyCatalogue(lang: string) {
    return this.req<{ lessons: Lesson[] }>('GET', `/api/v1/literacy/catalogue?lang=${encodeURIComponent(lang)}`);
  }
  literacyAnswer(input: { member_id: string; lesson_id: string; option: number }) {
    return this.req<{ passed: boolean }>('POST', '/api/v1/literacy/answer', input);
  }
  literacyScore(memberId: string) {
    return this.req<{ passed: number; total: number }>('GET', `/api/v1/literacy/score?member_id=${encodeURIComponent(memberId)}`);
  }
  diasporaContribute(input: { rsa_id: string; currency: string; amount_minor: number }) {
    return this.req<DiasporaContribution>('POST', '/api/v1/diaspora/contributions', input);
  }
  diasporaList(rsaId: string) {
    return this.req<{ contributions: DiasporaContribution[]; total_kobo: number }>('GET', `/api/v1/diaspora/contributions?rsa_id=${encodeURIComponent(rsaId)}`);
  }

  // ---- Wave 9: retirement journeys (projection, one-view, transfers, instant top-up, FCY) ----
  retirementProjection(memberId: string, monthlyContribKobo: number, years: number) {
    const q = `?monthly_contrib_kobo=${monthlyContribKobo}&years=${years}`;
    return this.req<RetirementProjection>(
      'GET',
      `/api/v1/members/${encodeURIComponent(memberId)}/retirement-projection${q}`,
    );
  }
  retirementView(memberId: string) {
    return this.req<RetirementView>('GET', `/api/v1/members/${encodeURIComponent(memberId)}/retirement-view`);
  }
  transferTracking(transferId: string) {
    return this.req<TransferTracking>('GET', `/api/v1/transfers/${encodeURIComponent(transferId)}/tracking`);
  }
  instantContribution(input: InstantContributionRequest) {
    return this.req<InstantContributionResult>('POST', '/api/v1/contributions/instant', input);
  }
  fcyBalance(memberId: string) {
    return this.req<FcyBalance>('GET', `/api/v1/members/${encodeURIComponent(memberId)}/fcy/balance`);
  }

  // ---- Tranche 20: case management + CRM (member self-service) ----
  myCases(memberId: string) {
    return this.req<{ cases: MemberCase[] }>('GET', `/api/v1/members/${encodeURIComponent(memberId)}/cases`);
  }
  raiseCase(memberId: string, type: 'COMPLAINT' | 'SERVICE_REQUEST' | 'GENERAL', subject: string, description: string, channel = 'WEB') {
    return this.req<{ case: MemberCase; merged: boolean }>(
      'POST',
      `/api/v1/members/${encodeURIComponent(memberId)}/cases?channel=${channel}`,
      { type, subject, description },
    );
  }
  rateCase(caseId: string, score: number) {
    return this.req<MemberCase>('POST', `/api/v1/cases/${encodeURIComponent(caseId)}/csat`, { score });
  }

  // ---- Tranche 21: forms, documents, branches, news, disclosures, funds, eKYC ----
  formsList(category?: string) {
    const q = category ? `?category=${encodeURIComponent(category)}` : '';
    return this.req<{ forms: PfaForm[] }>('GET', `/api/v1/forms${q}`);
  }
  myDocuments(memberId: string) {
    return this.req<{ documents: MemberDoc[] }>('GET', `/api/v1/documents/mine?member_id=${encodeURIComponent(memberId)}`);
  }
  submitDocument(input: SubmitDocumentRequest) {
    return this.req<MemberDoc>('POST', '/api/v1/documents', input);
  }
  branchesList(state?: string) {
    const q = state ? `?state=${encodeURIComponent(state)}` : '';
    return this.req<{ branches: Branch[] }>('GET', `/api/v1/branches${q}`);
  }
  branchAvailability(branchId: string, date: string) {
    return this.req<{ slots: number[] }>(
      'GET',
      `/api/v1/branches/${encodeURIComponent(branchId)}/availability?date=${encodeURIComponent(date)}`,
    );
  }
  bookAppointment(input: BookAppointmentRequest) {
    return this.req<Appointment>('POST', '/api/v1/appointments', input);
  }
  myAppointments(memberId: string) {
    return this.req<{ appointments: Appointment[] }>('GET', `/api/v1/appointments?member_id=${encodeURIComponent(memberId)}`);
  }
  newsFeed(category?: string) {
    const q = category ? `?category=${encodeURIComponent(category)}` : '';
    return this.req<{ articles: Article[] }>('GET', `/api/v1/news${q}`);
  }
  disclosuresList() {
    return this.req<{ disclosures: Disclosure[] }>('GET', '/api/v1/disclosures');
  }
  fundPerformance() {
    return this.req<{ performance: Record<string, FundPerf> }>('GET', '/api/v1/funds/performance');
  }
  ekycStart(memberId: string) {
    return this.req<EkycSession>('POST', '/api/v1/ekyc/sessions', { member_id: memberId });
  }
  ekycGet(id: string) {
    return this.req<EkycSession>('GET', `/api/v1/ekyc/sessions/${encodeURIComponent(id)}`);
  }
  ekycSubmitDocument(id: string, input: EkycDocumentSubmission) {
    return this.req<EkycSession>('POST', `/api/v1/ekyc/sessions/${encodeURIComponent(id)}/document`, input);
  }
  ekycVerifyIdentity(id: string, input: EkycIdentityVerification) {
    return this.req<EkycSession>('POST', `/api/v1/ekyc/sessions/${encodeURIComponent(id)}/identity`, input);
  }
  ekycSubmitBiometric(id: string, frames: string[]) {
    return this.req<EkycSession>('POST', `/api/v1/ekyc/sessions/${encodeURIComponent(id)}/biometric`, { frames });
  }
  ekycDecide(id: string) {
    return this.req<EkycSession>('POST', `/api/v1/ekyc/sessions/${encodeURIComponent(id)}/decide`);
  }

  // ---- Wave 30: consolidated verification status (Track B event-trigger
  // framework; coded against the agreed contract — endpoint lands with the
  // member-svc event-trigger work). One read: eKYC session state, KYB
  // business states, open triggers and liveness pairing requirements.
  async verificationStatus(memberId: string): Promise<ApiResult<VerificationStatus>> {
    const r = await this.req<unknown>(
      'GET',
      `/api/v1/members/${encodeURIComponent(memberId)}/verification/status`,
    );
    return { ...r, data: normaliseVerificationStatus(r.data, memberId) };
  }
}

type RawSession = { id?: string; state?: string; decision?: string; case_id?: string };
type RawStatus = {
  member_id?: string;
  kyc?: VerificationStatus['kyc'];
  ekyc?: { sessions?: RawSession[] | null; active_session_id?: string } | null;
  kyb?: VerificationKyb[] | { businesses?: VerificationKyb[] | null } | null;
  triggers?: VerificationTrigger[] | { open?: VerificationTrigger[] | null; acked?: VerificationTrigger[] | null } | null;
  liveness?: Partial<LivenessRequirement> | null;
};

/** normaliseVerificationStatus maps the member-svc reply onto the page's
    shape. The server sends ekyc.sessions + active_session_id, kyb.businesses and
    triggers.{open,acked}; the page reads kyc, kyb[] and triggers[]. A flat
    reply in the page's own shape passes through unchanged. */
export function normaliseVerificationStatus(raw: unknown, memberId: string): VerificationStatus {
  const r = (raw ?? {}) as RawStatus;
  let kyc = r.kyc ?? null;
  if (!kyc && r.ekyc) {
    const sessions = r.ekyc.sessions ?? [];
    const s = sessions.find((x) => x.id === r.ekyc?.active_session_id) ?? sessions[sessions.length - 1];
    if (s?.state) kyc = { session_id: s.id, state: s.state, decision: s.decision || undefined, case_id: s.case_id };
  }
  const kyb = Array.isArray(r.kyb) ? r.kyb : (r.kyb?.businesses ?? []);
  const triggers = Array.isArray(r.triggers)
    ? r.triggers
    : [...(r.triggers?.open ?? []), ...(r.triggers?.acked ?? [])];
  const liveness: LivenessRequirement = {
    pairing_required: r.liveness?.pairing_required === true,
    actions: r.liveness?.actions ?? null,
  };
  return { member_id: r.member_id ?? memberId, kyc, kyb, triggers, liveness };
}

export interface MemberCase {
  id: string;
  type: string;
  subject: string;
  description: string;
  status: string;
  priority: string;
  source: string;
  created_at: string;
  due_at: string;
  sla_breached: boolean;
  resolution?: string;
  resolution_code?: string;
  csat?: number;
  comments?: { author: string; body: string; at: string }[];
}

/** formatNaira renders integer kobo as ₦ currency (no floats in the API). */
export const formatNaira = (kobo: number): string =>
  new Intl.NumberFormat('en-NG', { style: 'currency', currency: 'NGN' }).format(kobo / 100);

/** formatUsd renders integer cents as $ currency. FCY balances are NEVER
    converted to naira — the member's dollar account is shown as-is. */
export const formatUsd = (cents: number): string =>
  new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' }).format(cents / 100);

// ---- Wave 9 types (backend contract, Track C) ----

/** RetirementProjection answers "wetin my pension go be?" — a sustainable
    monthly draw plus the year-by-year glide path. */
export interface RetirementProjection {
  sustainable_monthly_kobo: number;
  depletion_age: number;
  assumptions: {
    real_return_bps: number;
    inflation_bps: number;
    life_expectancy_years: number;
  };
  projection: ProjectionYear[] | null;
}

export interface ProjectionYear {
  year: number;
  age: number;
  balance_kobo: number;
  annual_draw_kobo: number;
}

/** RetirementView is the "one retirement view": naira RSA, FCY dollars
    (never converted), legacy entitlements and the NSITF credit. */
export interface RetirementView {
  rsa: { balance_kobo: number; fund_id: string; fund_name: string };
  fcy: { balance_cents: number; currency: string } | null;
  legacy: { scheme: string; entitlement_kobo: number; note: string }[] | null;
  nsitf_credit_kobo: number;
  total_kobo: number;
  total_note: string;
}

/** TransferTracking is the milestone timeline for an RSA transfer window. */
export interface TransferTracking {
  transfer_id: string;
  status: string;
  quarter: string;
  etd: string;
  milestones: TransferMilestone[] | null;
}

export interface TransferMilestone {
  at: string;
  status: string;
  note: string;
}

export type InstantRail = 'paystack' | 'opay' | 'nip';

export interface InstantContributionRequest {
  member_id: string;
  amount_kobo: number;
  rail: InstantRail;
}

/** NipInstruction is the structured NIP bank-transfer instruction
    (internal/vendors NIPInstruction). The member transfers from their bank
    app; the session id goes in the transfer narration for recon. */
export interface NipInstruction {
  bank_name: string;
  bank_code: string;
  account_number: string;
  account_name: string;
  amount_kobo: number;
  session_id?: string;
}

/** InstantContributionResult: exactly one of authorization_url (Paystack),
    ussd_code (OPay) or nip_instruction (bank transfer) is set. EFCC-
    reportable when the amount is ₦5,000,000 or more. The backend renders
    nip_instruction as the structured NipInstruction object; a plain string
    is tolerated for older deployments. */
export interface InstantContributionResult {
  reference: string;
  rail: InstantRail;
  authorization_url?: string;
  ussd_code?: string;
  nip_instruction?: string | NipInstruction;
  status: string;
  efcc_reportable?: boolean;
}

/** FcyBalance is the diaspora member's USD (FCY / Fund VII) position.
    Matches cmd/member-svc fcyBalance: account view + ledger projection,
    all integer USD cents. Dollars are NEVER converted to naira. */
export interface FcyAccount {
  member_id: string;
  currency: string; // "USD"
  retirement_cents: number;
  contingent_cents: number;
  total_cents: number;
  source_type: string; // "NRNOA" | "DOMICILIARY"
  nfiu_threshold_cents: number;
}

export interface FcyBalance {
  account: FcyAccount;
  ledger_balance_cents: number;
}

// ---- Tranche 19 types (exact Go handler contracts) ----
export interface AdvisoryProjection {
  balance_now_kobo: number;
  monthly_contrib_kobo: number;
  years_to_retire: number;
  annual_return_bps: number;
  projected_balance_kobo: number;
  expected_pension_kobo: number;
  target_pension_kobo: number;
  gap_kobo: number;
  extra_monthly_kobo: number;
  on_track: boolean;
}
export interface EscalationRule {
  id: string;
  member_id: string;
  base_rate_bps: number;
  step_bps: number;
  max_bps: number;
  current_bps: number;
  opted_out: boolean;
}
export interface RoundupWallet {
  id: string;
  member_id: string;
  step_kobo: number;
  monthly_cap_kobo: number;
  swept_kobo: number;
  swept_this_month_kobo: number;
}
export interface GlidepathMember {
  member_id: string;
  age_years: number;
  retired: boolean;
  fund: string; // "I" | "II" | "III" | "IV"
  aggressive: boolean;
}
export interface GlidepathSwitch { id: string; from: string; to: string; at: string }
export interface MortgageApplication {
  id: string;
  member_id: string;
  rsa_balance_kobo: number;
  amount_kobo: number;
  lender_ref: string;
  status: string;
  reason?: string;
  events: string[];
}
export interface ClaimsPack {
  id: string;
  rsa_id: string;
  items: { label: string; done: boolean }[];
  score: number; // 0-100; 100 = straight-through
  stp: boolean;
  missing: string[];
}
export interface Beneficiary { name: string; relationship: string; phone: string; share_bps: number }
export interface Nomination {
  id: string;
  member_id: string;
  version: number;
  beneficiaries: Beneficiary[];
  next_reconfirm_due: string;
  superseded: boolean;
}
export interface Lesson {
  id: string;
  lang: string;
  title: string;
  body: string;
  question: string;
  options: string[];
}
export interface DiasporaContribution {
  id: string;
  rsa_id: string;
  currency: string;
  credited_kobo: number;
}

// ---- Tranche 21 types (member-svc handler contracts) ----

/** PfaForm is a published, downloadable member form (named PfaForm to avoid
    clashing with DOM naming habits; wire name is "Form"). */
export interface PfaForm {
  id: string;
  code: string;
  title: string;
  category: string;
  version: string;
  description: string;
  ref: string;
  sha256: string;
  active: boolean;
  published_at: string;
}

export type DocKind =
  | 'PASSPORT_PHOTO'
  | 'NIN_SLIP'
  | 'ID_CARD'
  | 'PROOF_OF_ADDRESS'
  | 'BIRTH_CERTIFICATE'
  | 'EMPLOYMENT_LETTER';

export type MemberDocStatus = 'SUBMITTED' | 'UNDER_REVIEW' | 'APPROVED' | 'REJECTED';

export interface MemberDoc {
  id: string;
  member_id: string;
  kind: string;
  filename: string;
  mime: string;
  size: number;
  ref: string;
  sha256: string;
  status: MemberDocStatus;
  review_note: string;
  submitted_at: string;
}

export interface SubmitDocumentRequest {
  member_id: string;
  kind: DocKind;
  filename: string;
  mime: string;
  size: number;
  ref: string;
  sha256: string;
}

export interface Branch {
  id: string;
  name: string;
  address: string;
  city: string;
  state: string;
  phone: string;
  email: string;
  open_hours: string;
  slot_minutes: number;
  slots_per_day: number;
  active: boolean;
}

export type AppointmentStatus = 'BOOKED' | 'CHECKED_IN' | 'DONE' | 'CANCELLED' | 'NO_SHOW';

export interface Appointment {
  id: string;
  branch_id: string;
  member_id: string;
  date: string;
  slot: number;
  purpose: string;
  status: AppointmentStatus;
  booked_at: string;
}

export interface BookAppointmentRequest {
  branch_id: string;
  member_id: string;
  date: string;
  slot: number;
  purpose: string;
}

export type ArticleCategory = 'PENCOM_NOTICE' | 'INDUSTRY' | 'PRODUCT' | 'EDUCATION';

export interface Article {
  id: string;
  title: string;
  body: string;
  category: ArticleCategory;
  pinned: boolean;
  published_at: string;
}

export interface Disclosure {
  id: string;
  kind: string;
  title: string;
  period: string;
  ref: string;
  sha256: string;
  published_at: string;
  published_by: string;
}

export interface FundPerf {
  fund_id: string;
  as_of: string;
  unit_price_kobo: number;
  return_3m_bps?: number;
  return_6m_bps?: number;
  return_12m_bps?: number;
  return_36m_bps?: number;
  ytd_bps?: number;
}

export type EkycDecision = '' | 'AUTO_APPROVE' | 'MANUAL_REVIEW' | 'REJECT';

/** EkycSession is the eKYC pipeline state machine snapshot (named EkycSession
    to avoid clashing with src/session.ts Session). */
export interface EkycSession {
  id: string;
  state: string;
  document: { kind: string; confidence: number; expired: boolean };
  nin_verified: boolean;
  bvn_verified: boolean;
  liveness_score: number;
  liveness_passed: boolean;
  face_score: number;
  face_matched: boolean;
  risk_score: number;
  risk_flags: string[];
  decision: EkycDecision;
  case_id: string;
  created_at: string;
}

export interface EkycDocumentSubmission {
  kind: string;
  ref: string;
  image_b64: string;
  use_vlm: boolean;
}

export interface EkycIdentityVerification {
  nin: string;
  bvn?: string;
  name: string;
  dob: string;
  phone: string;
}

// ---- Wave 30 types (verification event-trigger contract, Track B) ----

/** VerificationTrigger is one durable event-trigger record from the
    verification framework (internal/kyctrig JSON shape): a document that
    expired (event document.expiring → action open_ekyc_session at refresh
    level), a new-device review (member.device.changed → flag_device_review),
    and so on. `action`/`state` stay open so the UI degrades gracefully on
    trigger kinds the client does not know yet. */
export interface VerificationTrigger {
  id: string;
  event: string;
  action: string;
  subject_kind: string; // MEMBER | EMPLOYER | BUSINESS | RSA
  subject_id: string;
  level?: string; // basic | refresh (eKYC session level)
  state: 'OPEN' | 'ACKED' | 'RESOLVED' | string;
  detail?: string;
  session_id?: string;
  business_id?: string;
  case_id?: string;
  created_at: string;
  acked_by?: string;
  acked_at?: string;
}

/** VerificationKyb is the KYB half of the consolidated status: the member's
    businesses and their review states. */
export interface VerificationKyb {
  employer_id: string;
  name: string;
  status: string;
}

/** LivenessRequirement flags that a high-value action (large withdrawal,
    RSA transfer) needs a challenge-response liveness pairing first
    (docs/LIVENESS.md). */
export interface LivenessRequirement {
  pairing_required: boolean;
  actions: string[] | null;
}

/** VerificationStatus is the consolidated read behind
    GET /api/v1/members/{id}/verification/status. */
export interface VerificationStatus {
  member_id: string;
  kyc: { session_id?: string; state: string; decision?: string; case_id?: string } | null;
  kyb: VerificationKyb[] | null;
  triggers: VerificationTrigger[] | null;
  liveness: LivenessRequirement | null;
}
