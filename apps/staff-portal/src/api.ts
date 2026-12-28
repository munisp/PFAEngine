// Typed API client for the staff portal — tenant-scoped (X-Tenant-ID, §6).
export interface Tenant { id: string; name: string; license_no: string; deployment: string }
// ReconException matches the member-svc recon engine shape
// (GET /api/v1/recon/exceptions): resolutions post real ledger entries,
// recorded in ledger_entries.
export interface ReconException {
  id: string; tenant_id: string; employer_id: string; reason: string;
  expected_kobo: number; received_kobo: number; rsa_pin: string;
  raised_at: string; resolved_at?: string; resolution?: string;
  resolved_by?: string; ledger_entries?: string[];
}
export interface Claim { id: string; rsa_id: string; type: string; amount_kobo: number; state: string; submitted_by: string; submitted_at?: string; decided_by?: string; decision_reason?: string }
export interface EmployerRow { id: string; name: string; rc_number: string; compliance_state: string; registered_at: string; contact?: string; remittance_terms?: string }
export interface OnbStep { name: string; required: boolean; done: boolean; at?: string }
export interface OnbCase { id: string; status: string; steps: OnbStep[]; submitted_by: string; approved_by?: string; reject_reason?: string; created_at: string }
export interface NewMemberInput { full_name: string; dob: string; phone: string; email?: string; nin: string; bvn?: string }
export interface NewMemberResult { member_id: string; full_name: string; nin_verified: boolean; bvn_verified: boolean; duplicate_of?: string }
export interface MemberRow { id: string; full_name: string; phone: string; created_at: string; fund_id?: string; fund_name?: string; pin?: string }
export interface RsaRow { id: string; person_id: string; fund_id: string; status: string; pin?: string }
export interface Transfer { id: string; rsa_id: string; direction: string; value_kobo: number; state: string; quarter: string }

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
    return { 'Content-Type': 'application/json', 'X-Tenant-ID': this.tenantId, ...(this.token ? { Authorization: `Bearer ${this.token}` } : {}) };
  }
  async req<T>(method: string, path: string, body?: unknown): Promise<T> {
    const res = await fetch(this.base + path, { method, headers: this.headers(), body: body ? JSON.stringify(body) : undefined });
    if (!res.ok) {
      // A refused or expired session: tell the shell, which returns the
      // user to sign-in with a plain message (the login call itself is
      // excluded — a wrong password is handled on the form).
      if (res.status === 401 && this.token && path !== '/v1/login' && typeof window !== 'undefined') {
        window.dispatchEvent(new Event('pfa:session-ended'));
      }
      throw new Error(`${res.status}: ${await res.text()}`);
    }
    return res.json();
  }
  login(email: string, password: string, totp: string) {
    return this.req<{ token: string }>('POST', '/v1/login', { email, password, totp });
  }
  // Recon queue: member-svc is the live endpoint (the legacy
  // reconciliation-svc /v1/reconciliation/* shapes are dead). The service
  // returns a bare exception array; aging buckets are derived client-side
  // from raised_at (0-7 / 8-30 / 31-90 / 90+ days).
  async exceptions(): Promise<{ exceptions: ReconException[]; aged_buckets: Record<string, number> }> {
    const list = await this.req<ReconException[]>('GET', '/api/v1/recon/exceptions');
    const aged: Record<string, number> = { '0-7': 0, '8-30': 0, '31-90': 0, '90+': 0 };
    const now = Date.now();
    for (const e of list ?? []) {
      const days = Math.max(0, Math.floor((now - Date.parse(e.raised_at)) / 86400000));
      aged[days <= 7 ? '0-7' : days <= 30 ? '8-30' : days <= 90 ? '31-90' : '90+']++;
    }
    return { exceptions: list ?? [], aged_buckets: aged };
  }
  // The resolver identity comes from the verified staff token (member-svc
  // derives the actor from auth claims); `actor` is accepted for
  // call-site compatibility but is not sent.
  resolveException(id: string, resolution: string, actor: string) {
    void actor;
    return this.req<{ id: string; resolution: string; resolved_by: string; ledger_entries?: string[] }>(
      'POST', `/api/v1/recon/exceptions/${id}/resolve`, { resolution });
  }
  claims() {
    return this.req<{ claims: Claim[] }>('GET', '/api/v1/claims');
  }
  employers() {
    return this.req<{ employers: EmployerRow[] }>('GET', '/api/v1/employers');
  }
  registerEmployer(body: { name: string; rc_number: string; contact: string; remittance_terms: string }) {
    return this.req<{ employer: EmployerRow; case_id: string }>('POST', '/api/v1/employers', body);
  }
  employerOnboarding(id: string) {
    return this.req<{ employer: EmployerRow; case: OnbCase }>('GET', `/api/v1/employers/${id}/onboarding`);
  }
  employerStep(id: string, step: string, body: unknown = {}) {
    return this.req<OnbCase>('POST', `/api/v1/employers/${id}/steps/${step}`, body);
  }
  approveEmployer(id: string) {
    return this.req<{ employer_id: string; compliance_state: string }>('POST', `/api/v1/employers/${id}/approve`, {});
  }
  members() {
    return this.req<{ members: MemberRow[] }>('GET', '/api/v1/members');
  }
  newMember(body: NewMemberInput) {
    return this.req<NewMemberResult>('POST', '/api/v1/members', body);
  }
  openRsa(memberId: string, fundId: string, nin: string) {
    return this.req<RsaRow>('POST', `/api/v1/members/${memberId}/rsa`, { fund_id: fundId, nin });
  }
  memberLogin(memberId: string, password: string) {
    return this.req<{ username: string }>('POST', `/api/v1/members/${memberId}/login`, { password });
  }
  decideClaim(id: string, approver: string, approve: boolean, reason: string) {
    return this.req<Claim>('POST', `/api/v1/claims/${id}/decision`, { approver, approve, reason });
  }
  auditExport(approver1: string, approver2: string) {
    return this.req<{ count: number }>('POST', '/v1/audit/export', { approver1, approver2 });
  }
  // Wave 10 (Track C): legacy entitlement ingestion (raw body — CSV,
  // JSONL, or a JSON envelope; all-or-nothing, idempotent per tenant by
  // source_ref).
  async legacyIngest(payload: string, contentType: 'application/json' | 'application/x-ndjson' | 'text/csv') {
    const res = await fetch(this.base + '/api/v1/ops/legacy-ingest', {
      method: 'POST',
      headers: { 'Content-Type': contentType, 'X-Tenant-ID': this.tenantId, ...(this.token ? { Authorization: `Bearer ${this.token}` } : {}) },
      body: payload,
    });
    if (!res.ok) {
      // A refused or expired session: tell the shell, which returns the
      // user to sign-in with a plain message (the login call itself is
      // excluded — a wrong password is handled on the form).
      if (res.status === 401 && this.token && typeof window !== 'undefined') {
        window.dispatchEvent(new Event('pfa:session-ended'));
      }
      throw new Error(`${res.status}: ${await res.text()}`);
    }
    return res.json() as Promise<{ tenant: string; applied: number; duplicates: number }>;
  }

  // ---- Tranche 19: innovation operations (member-svc /api/v1) ----
  fraudCases(openOnly: boolean) {
    return this.req<{ cases: any[] }>('GET', `/api/v1/fraud/cases${openOnly ? '?open=1' : ''}`);
  }
  fraudResolve(caseId: string, status: 'CONFIRMED_FRAUD' | 'CLEARED') {
    return this.req('POST', '/api/v1/fraud/resolve', { case_id: caseId, status });
  }
  agentsLeaderboard() {
    return this.req<{ leaderboard: Record<string, number>; names?: Record<string, string> }>('GET', '/api/v1/agents/leaderboard');
  }
  regfileList() {
    return this.req<{ filings: any[] }>('GET', '/api/v1/regfile/filings');
  }
  regfileGenerate(id: string, payload: string) {
    return this.req('POST', '/api/v1/regfile/generate', { id, payload });
  }
  readinessReport(employerId: string, inputs: {
    remittances_on_time: number; remittances_total: number;
    employees_covered: number; employees_total: number; avg_contrib_bps: number;
  }) {
    const period = new Date().toISOString().slice(0, 7);
    return this.req<any>('POST', '/api/v1/readiness/reports', { employer_id: employerId, period, inputs });
  }

  // ---- Tranche 20: unified case management + CRM ----
  casesList(q: { status?: string; type?: string; queue?: string; open?: boolean; breached?: boolean; member_id?: string }) {
    const p = new URLSearchParams();
    if (q.status) p.set('status', q.status);
    if (q.type) p.set('type', q.type);
    if (q.queue) p.set('queue', q.queue);
    if (q.member_id) p.set('member_id', q.member_id);
    if (q.open) p.set('open', '1');
    if (q.breached) p.set('breached', '1');
    const s = p.toString();
    return this.req<{ cases: CaseRow[] }>('GET', '/api/v1/cases' + (s ? `?${s}` : ''));
  }
  caseGet(id: string) { return this.req<CaseRow>('GET', `/api/v1/cases/${id}`); }
  caseTransition(id: string, status: string, note: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/transition`, { status, note });
  }
  caseAssign(id: string, assignee: string, queue?: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/assign`, { assignee, queue });
  }
  caseComment(id: string, body: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/comments`, { body });
  }
  caseAddTask(id: string, title: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/tasks`, { title });
  }
  caseCompleteTask(id: string, taskId: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/tasks/${taskId}/complete`, {});
  }
  caseResolve(id: string, resolution: string, code: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/resolve`, { resolution, code });
  }
  caseEscalate(id: string, reason: string) {
    return this.req<CaseRow>('POST', `/api/v1/cases/${id}/escalate`, { reason });
  }
  caseSweep() { return this.req<{ breached: CaseRow[]; count: number }>('POST', '/api/v1/cases/sweep', {}); }
  caseStats() { return this.req<CaseStats>('GET', '/api/v1/cases/stats'); }
  crmMember360(memberId: string) { return this.req<Member360>('GET', `/api/v1/crm/members/${memberId}/360`); }
  crmTimeline(memberId: string) {
    return this.req<{ timeline: Interaction[] }>('GET', `/api/v1/crm/members/${memberId}/timeline`);
  }
  crmSegmentMembers(tag: string) {
    return this.req<{ segment: string; members: { member_id: string; name: string; segments: string[] }[] }>('GET', `/api/v1/crm/segments/${tag}/members`);
  }
  crmCampaigns() { return this.req<{ campaigns: Campaign[] }>('GET', '/api/v1/crm/campaigns'); }
  crmCreateCampaign(name: string, segment: string, channel: string, message: string) {
    return this.req<Campaign>('POST', '/api/v1/crm/campaigns', { name, segment, channel, message });
  }
  crmLaunchCampaign(id: string) {
    return this.req<Campaign>('POST', `/api/v1/crm/campaigns/${id}/launch`, {});
  }
  crmComplaintsRegister(from: string, to: string) {
    return this.req<{ register: ComplaintRow[] }>('GET', `/api/v1/crm/complaints/register?from=${from}&to=${to}`);
  }

  // ---- Tranche 21: documents, news CMS, disclosures, branches, NAV, eKYC/KYB ----
  docsPending() { return this.req<{ documents: StaffDoc[] }>('GET', '/api/v1/documents/pending'); }
  docReview(id: string, approve: boolean, note: string) {
    return this.req<StaffDoc>('POST', `/api/v1/documents/${id}/review`, { approve, note });
  }

  newsDrafts() { return this.req<{ articles: Article[] }>('GET', '/api/v1/news/drafts'); }
  newsFeed() { return this.req<{ articles: Article[] }>('GET', '/api/v1/news'); }
  newsCreate(title: string, body: string, category: string, pinned: boolean) {
    return this.req<Article>('POST', '/api/v1/news', { title, body, category, pinned });
  }
  newsPublish(id: string) { return this.req<Article>('POST', `/api/v1/news/${id}/publish`, {}); }
  newsArchive(id: string) { return this.req<Article>('POST', `/api/v1/news/${id}/archive`, {}); }

  disclosuresList() { return this.req<{ disclosures: Disclosure[] }>('GET', '/api/v1/disclosures'); }
  disclosurePublish(kind: string, title: string, period: string, ref: string, sha256: string) {
    return this.req<Disclosure>('POST', '/api/v1/disclosures', { kind, title, period, ref, sha256 });
  }

  branchesList() { return this.req<{ branches: Branch[] }>('GET', '/api/v1/branches'); }
  branchAdd(body: BranchInput) { return this.req<Branch>('POST', '/api/v1/branches', body); }
  appointmentsList(branchId?: string, date?: string) {
    const p = new URLSearchParams();
    if (branchId) p.set('branch_id', branchId);
    if (date) p.set('date', date);
    const s = p.toString();
    return this.req<{ appointments: Appt[] }>('GET', '/api/v1/appointments' + (s ? `?${s}` : ''));
  }
  apptTransition(id: string, to: string) {
    return this.req<Appt>('POST', `/api/v1/appointments/${id}/transition`, { to });
  }

  fundNavPublish(fundId: string, date: string, priceKobo: number) {
    return this.req('POST', `/api/v1/funds/${fundId}/nav`, { date, price: priceKobo });
  }
  fundSeries(fundId: string) {
    return this.req<{ series: NavPoint[] }>('GET', `/api/v1/funds/${fundId}/nav/series`);
  }
  fundPerformance() {
    return this.req<{ performance: Record<string, FundPerf> }>('GET', '/api/v1/funds/performance');
  }

  ekycSessions(state?: string) {
    return this.req<{ sessions: EkycSession[] }>('GET', '/api/v1/ekyc/sessions' + (state ? `?state=${state}` : ''));
  }
  ekycOverride(id: string, approve: boolean, note: string) {
    return this.req<EkycSession>('POST', `/api/v1/ekyc/sessions/${id}/override`, { approve, note });
  }
  ekycHealth() {
    return this.req<EkycHealth>('GET', '/api/v1/ekyc/health');
  }

  kybList(status?: string) {
    return this.req<{ businesses: KybBiz[] }>('GET', '/api/v1/kyb/businesses' + (status ? `?status=${status}` : ''));
  }
  kybSubmit(body: KybInput) { return this.req<KybBiz>('POST', '/api/v1/kyb/businesses', body); }
  kybReview(id: string, approve: boolean, note: string) {
    return this.req<KybBiz>('POST', `/api/v1/kyb/businesses/${id}/review`, { approve, note });
  }

  // ---- Wave 30: verification event-trigger framework (Track B contract;
  // endpoints land with the member-svc trigger work). The ops queue lists
  // open verification triggers; ack records that an officer has seen and
  // actioned one. The member summary reuses the consolidated member read.
  verificationTriggers(state?: string) {
    return this.req<{ triggers: VerificationTrigger[] }>(
      'GET',
      '/api/v1/ops/verification/triggers' + (state ? `?state=${encodeURIComponent(state)}` : ''),
    );
  }
  verificationTriggerAck(id: string, note: string) {
    return this.req<VerificationTrigger>(
      'POST',
      `/api/v1/ops/verification/triggers/${encodeURIComponent(id)}/ack`,
      { note },
    );
  }
  verificationMemberStatus(memberId: string) {
    return this.req<VerificationStatus>(
      'GET',
      `/api/v1/members/${encodeURIComponent(memberId)}/verification/status`,
    );
  }

  // ---- Wave 13 Track G: employer compliance (employer-portal via the
  // gateway; the staff identity goes in the X-Actor header) ----
  private async reqActor<T>(method: string, path: string, actor: string, body?: unknown): Promise<T> {
    const res = await fetch(this.base + path, {
      method,
      headers: { ...this.headers(), 'X-Actor': actor },
      body: body ? JSON.stringify(body) : undefined,
    });
    if (!res.ok) {
      // A refused or expired session: tell the shell, which returns the
      // user to sign-in with a plain message (the login call itself is
      // excluded — a wrong password is handled on the form).
      if (res.status === 401 && this.token && typeof window !== 'undefined') {
        window.dispatchEvent(new Event('pfa:session-ended'));
      }
      throw new Error(`${res.status}: ${await res.text()}`);
    }
    return res.json();
  }
  pccApplications(employerId: string) {
    return this.req<{ applications: PCCApplication[] }>('GET', `/api/v1/employers/${employerId}/pcc/applications`);
  }
  pccCreate(employerId: string, actor: string, periodYear: number) {
    return this.reqActor<{ application: PCCApplication }>('POST', `/api/v1/employers/${employerId}/pcc/applications`, actor, { period_year: periodYear });
  }
  pccRefresh(employerId: string, appId: string, actor: string) {
    return this.reqActor<{ application: PCCApplication }>('POST', `/api/v1/employers/${employerId}/pcc/applications/${appId}/refresh`, actor, {});
  }
  pccSubmit(employerId: string, appId: string, actor: string) {
    return this.reqActor<{ application: PCCApplication }>('POST', `/api/v1/employers/${employerId}/pcc/applications/${appId}/submit`, actor, {});
  }
  pccReview(employerId: string, appId: string, actor: string, decision: 'APPROVE' | 'REJECT', reason: string) {
    return this.reqActor<{ application: PCCApplication }>('POST', `/api/v1/employers/${employerId}/pcc/applications/${appId}/review`, actor, { decision, reason });
  }
  // pack.pdf is a binary download: fetch with the tenant/actor headers
  // and hand the blob to the view (an <a href> could not send them).
  async pccPackPdf(employerId: string, appId: string, actor: string): Promise<Blob> {
    const res = await fetch(`${this.base}/api/v1/employers/${employerId}/pcc/applications/${appId}/pack.pdf`, {
      headers: { 'X-Tenant-ID': this.tenantId, 'X-Actor': actor, ...(this.token ? { Authorization: `Bearer ${this.token}` } : {}) },
    });
    if (!res.ok) {
      // A refused or expired session: tell the shell, which returns the
      // user to sign-in with a plain message (the login call itself is
      // excluded — a wrong password is handled on the form).
      if (res.status === 401 && this.token && typeof window !== 'undefined') {
        window.dispatchEvent(new Event('pfa:session-ended'));
      }
      throw new Error(`${res.status}: ${await res.text()}`);
    }
    return res.blob();
  }
  groupLifeGet(employerId: string, actor: string) {
    return this.reqActor<{ employer_id: string; current: GroupLifePolicy | null; history: GroupLifePolicy[] }>(
      'GET', `/api/v1/employers/${employerId}/group-life`, actor);
  }
  groupLifeRegister(employerId: string, actor: string, body: GroupLifeRegisterInput) {
    return this.reqActor<{ policy: GroupLifePolicy; superseded: GroupLifePolicy | null }>(
      'POST', `/api/v1/employers/${employerId}/group-life`, actor, body);
  }
  groupLifeVerify(employerId: string, policyId: string, actor: string) {
    return this.reqActor<{ policy: GroupLifePolicy }>(
      'POST', `/api/v1/employers/${employerId}/group-life/${policyId}/verify`, actor, {});
  }
  groupLifeCoverage(employerId: string, actor: string) {
    return this.reqActor<GroupLifeCoverage>('GET', `/api/v1/employers/${employerId}/group-life/coverage`, actor);
  }
  // Wave 14 Track D: PRA 2014 s.11 penalty settlement. Full settlement
  // only — the server nets the employer's outstanding charges on the WORM
  // ledger and 400 AMOUNT_MISMATCHs anything short; a double-settle is
  // 409 ALREADY_SETTLED; without the durable ledger (DATABASE_URL) the
  // route is 503 SETTLEMENT_UNAVAILABLE. There is no public GET for
  // outstanding penalties: the amount comes from the PCC evidence pack
  // (penalties_outstanding_kobo) or manual entry, guarded server-side.
  penaltiesSettle(employerId: string, actor: string, body: PenaltySettleInput) {
    return this.reqActor<PenaltySettleResult>('POST', `/api/v1/employers/${employerId}/penalties/settle`, actor, body);
  }

  // ---- Wave 15 Track B: accrued-rights actuarial valuation (staff).
  // THE MODEL IS AN ASSUMED-MODEL: every response carries
  // actuarial_review_required=true — the numbers are bond-documentation
  // inputs pending actuary sign-off, never actuarial advice. The
  // dual-control lifecycle COMPUTED -> REVIEWED -> SUBMITTED is
  // engine-enforced (reviewer != computer, stamped from the verified
  // claims actor — X-Actor is honoured via the AUTH_DEV_MODE bridge).
  accruedRuns() {
    return this.req<{ runs: AccruedRun[]; actuarial_review_required: boolean }>('GET', '/api/v1/accrued/valuations');
  }
  accruedRun(id: string) {
    return this.req<{ run: AccruedRun; rights: AccruedRight[]; actuarial_review_required: boolean }>(
      'GET', `/api/v1/accrued/valuations/${encodeURIComponent(id)}`);
  }
  accruedCreate(actor: string, body: AccruedCreateInput) {
    return this.reqActor<{ run: AccruedRun; rights: AccruedRight[]; actuarial_review_required: boolean }>(
      'POST', '/api/v1/accrued/valuations', actor, body);
  }
  accruedReview(id: string, actor: string) {
    return this.reqActor<{ run: AccruedRun; actuarial_review_required: boolean }>(
      'POST', `/api/v1/accrued/valuations/${encodeURIComponent(id)}/review`, actor, {});
  }
  accruedSubmit(id: string, actor: string) {
    return this.reqActor<{ run: AccruedRun; actuarial_review_required: boolean }>(
      'POST', `/api/v1/accrued/valuations/${encodeURIComponent(id)}/submit`, actor, {});
  }
  // The RBBRFA funded-ratio liability seam: 404 NO_SUBMITTED_RUN when the
  // employer has no submitted run (never a silent zero liability).
  accruedOutstanding(employerId: string) {
    return this.req<{ employer_id: string; outstanding_kobo: number; actuarial_review_required: boolean }>(
      'GET', `/api/v1/accrued/outstanding?employer_id=${encodeURIComponent(employerId)}`);
  }
  // The bond-documentation CSV is a download: fetch with the tenant/auth
  // headers and hand the blob to the view (an <a href> cannot send them).
  async accruedExportCsv(runId: string): Promise<Blob> {
    const res = await fetch(`${this.base}/api/v1/accrued/valuations/${encodeURIComponent(runId)}/export`, {
      headers: { 'X-Tenant-ID': this.tenantId, ...(this.token ? { Authorization: `Bearer ${this.token}` } : {}) },
    });
    if (!res.ok) {
      // A refused or expired session: tell the shell, which returns the
      // user to sign-in with a plain message (the login call itself is
      // excluded — a wrong password is handled on the form).
      if (res.status === 401 && this.token && typeof window !== 'undefined') {
        window.dispatchEvent(new Event('pfa:session-ended'));
      }
      throw new Error(`${res.status}: ${await res.text()}`);
    }
    return res.blob();
  }
  // RBBRFA funded-status projection (Wave 15 Track A): the funded ratio
  // against the outstanding accrued liability (funded_ratio_mille null
  // when the liability is unverified — never a fabricated ratio).
  bondFundStatus(employerId: string) {
    return this.req<{ status: BondFundStatus }>('GET', `/api/v1/bond-funds/${encodeURIComponent(employerId)}`);
  }

  // ---- Wave 15 Track C: ISPO (Irrevocable Standing Payment Order).
  // Register/waive stamp the registrar/waver from the verified claims
  // actor; the waiver is dual-controlled server-side (waver != registrar,
  // 409 DUAL_CONTROL; only SHORTFALL/PARTIAL deductions are waivable).
  ispoInstruments(employerId?: string) {
    const q = employerId?.trim() ? `?employer_id=${encodeURIComponent(employerId.trim())}` : '';
    return this.req<{ instruments: IspoInstrument[] }>('GET', `/api/v1/ispo/instruments${q}`);
  }
  ispoRegister(actor: string, body: IspoRegisterInput) {
    return this.reqActor<{ instrument: IspoInstrument; superseded: IspoInstrument | null }>(
      'POST', '/api/v1/ispo/instruments', actor, body);
  }
  ispoWaive(actor: string, instrumentId: string, period: string, reason: string) {
    return this.reqActor<{ deduction: IspoDeduction }>(
      'POST',
      `/api/v1/ispo/deductions/${encodeURIComponent(instrumentId)}/${encodeURIComponent(period)}/waive`,
      actor, { reason });
  }
  ispoCompliance(employerId: string, from: string, to: string) {
    const p = new URLSearchParams({ employer_id: employerId });
    if (from.trim()) p.set('from', from.trim());
    if (to.trim()) p.set('to', to.trim());
    return this.req<{ report: IspoComplianceReport }>('GET', `/api/v1/ispo/compliance?${p.toString()}`);
  }
}

// ---- Wave 13 Track G interfaces ----
export interface PCCRemittanceEvidence {
  source: string; outstanding_penalty_charges: number;
  penalties_outstanding_kobo: number; periods_with_arrears: number; clear: boolean;
}
export interface PCCGroupLifeEvidence { source: string; valid: boolean; detail?: string }
export interface PCCEvidence {
  generated_at: string; period_year: number;
  remittance: PCCRemittanceEvidence; group_life: PCCGroupLifeEvidence; findings?: string[];
}
export interface PCCApplication {
  tenant_id: string; id: string; employer_id: string; period_year: number; status: string;
  contributions_clear: boolean; group_life_valid: boolean; penalties_outstanding_kobo: number;
  evidence?: PCCEvidence;
  submitted_by?: string; submitted_at?: string; reviewed_by?: string; reviewed_at?: string;
  cert_ref?: string; issued_at?: string; expires_at?: string; notes?: string;
  created_at: string; updated_at: string;
}
export interface GroupLifePolicy {
  id: string; tenant_id: string; employer_id: string;
  insurer_name: string; insurer_licence: string; policy_number: string;
  coverage_kobo: number; premium_kobo: number; employees_covered: number;
  starts_on: string; expires_on: string; status: string;
  evidence_ref?: string; verified_by?: string; verified_at?: string;
  created_at: string; updated_at: string;
}
export interface GroupLifeRegisterInput {
  insurer_name: string; insurer_licence: string; policy_number: string;
  coverage_kobo: number; premium_kobo: number; employees_covered: number;
  starts_on: string; expires_on: string; evidence_ref: string;
}
export interface GroupLifeCoverage {
  employer_id: string; annual_emolument_kobo: number; required_kobo: number;
  covered: boolean; shortfall_kobo: number; data_gap: boolean;
  policy: GroupLifePolicy | null; compliance_state: string; emolument_source_error?: string;
}
// Wave 14 Track D: penalty settlement contract (POST
// /api/v1/employers/{id}/penalties/settle). month is optional — omit or
// send 0 to settle the whole period.
export interface PenaltySettleInput {
  period: string; month?: number; amount_kobo: number; bank_ref: string;
}
export interface PenaltySettleEntry { reference: string; entry_id: string; amount_kobo: number }
export interface PenaltySettleResult {
  settlement: {
    employer_id: string; period: string; month: number;
    total_kobo: number; bank_ref: string; entries: PenaltySettleEntry[];
  };
}

export interface CaseComment { author: string; body: string; at: string }
export interface CaseTask { id: string; title: string; done: boolean; done_by?: string }
export interface CaseEvent { at: string; actor: string; action: string; detail?: string }
export interface CaseRow {
  id: string; type: string; subject: string; description: string;
  member_id?: string; employer_id?: string; linked_kind?: string; linked_id?: string;
  source: string; status: string; priority: string; queue: string; assignee?: string;
  due_at: string; sla_breached: boolean; created_at: string; updated_at: string;
  resolved_at?: string; resolution?: string; resolution_code?: string; csat?: number;
  links?: string[]; comments?: CaseComment[]; tasks?: CaseTask[]; events?: CaseEvent[];
}
export interface CaseStats {
  total: number; open: number; breached: number;
  by_status: Record<string, number>; by_type: Record<string, number>; by_queue: Record<string, number>;
  avg_resolve_hours: number; csat_avg: number; csat_count: number;
  open_by_age_days: Record<string, number>;
}
export interface Interaction {
  id: string; member_id: string; channel: string; direction: string;
  kind: string; summary: string; case_id?: string; staff_id?: string; at: string;
}
export interface Member360 {
  member_id: string;
  facts: { member_id: string; joined_at: string; age_years: number; balance_kobo: number; micro_pension: boolean; diaspora: boolean };
  segments: string[];
  open_cases: CaseRow[]; recent_cases: CaseRow[];
  timeline: Interaction[];
  csat_avg: number; complaints_total: number; complaints_upheld: number;
}
export interface Campaign {
  id: string; name: string; segment: string; channel: string; message: string;
  status: string; recipients: number; created_at: string; launched_at?: string;
}
export interface ComplaintRow {
  case_id: string; member_id: string; subject: string; received_at: string;
  resolved_at?: string; status: string; outcome?: string; days_to_resolve: number; csat?: number;
}

// ---- Tranche 21 interfaces ----
export interface StaffDoc {
  id: string; member_id: string; kind: string; filename: string; mime: string;
  size_bytes: number; ref: string; sha256: string; status: string; uploaded_at: string;
}
export interface Article {
  id: string; title: string; body: string; category: string; status: string;
  pinned: boolean; created_at: string; published_at?: string;
}
export interface Disclosure {
  kind: string; title: string; period: string; ref: string; sha256: string; published_at: string;
}
export interface Branch {
  id: string; name: string; address: string; city: string; state: string;
  phone: string; email: string; open_hours: string; slot_minutes: number; slots_per_day: number;
}
export interface BranchInput {
  name: string; address: string; city: string; state: string; phone: string;
  email: string; open_hours: string; slot_minutes?: number; slots_per_day?: number;
}
export interface Appt {
  id: string; branch_id: string; member_id: string; date: string; slot: string;
  purpose: string; status: string; created_at: string;
}
export interface NavPoint { date: string; price_kobo: number }
export interface FundPerf {
  mtd_bps?: number; qtd_bps?: number; ytd_bps?: number; one_year_bps?: number;
  inception_bps?: number; nav_kobo?: number; as_of?: string;
}
export interface EkycEvent { at: string; actor: string; action: string; detail?: string }
export interface EkycSession {
  id: string; member_id: string; state: string; decision: string; risk_score: number;
  risk_flags: string[]; nin_verified: boolean; bvn_verified: boolean;
  liveness_score: number; face_score: number; case_id?: string; created_at: string;
  history: EkycEvent[];
}
export interface EkycHealth { ok: boolean; models_present?: Record<string, boolean>; error?: string }

// ---- Wave 30: verification event-trigger contract (Track B) ----
// One durable trigger record from the verification framework
// (internal/kyctrig JSON shape): re-verification due (action
// open_ekyc_session at refresh level), new-device review
// (flag_device_review), KYB re-screen, … `action`/`state` stay open so the
// queue degrades gracefully on trigger kinds the portal does not know yet.
export interface VerificationTrigger {
  id: string; event: string; action: string;
  subject_kind: string; subject_id: string; level?: string;
  state: 'OPEN' | 'ACKED' | 'RESOLVED' | string;
  detail?: string;
  session_id?: string; business_id?: string; case_id?: string;
  created_at: string; acked_by?: string; acked_at?: string;
}
export interface VerificationKyb { employer_id: string; name: string; status: string }
export interface LivenessRequirement { pairing_required: boolean; actions: string[] | null }
export interface VerificationStatus {
  member_id: string;
  kyc: { session_id?: string; state: string; decision?: string; case_id?: string } | null;
  kyb: VerificationKyb[] | null;
  triggers: VerificationTrigger[] | null;
  liveness: LivenessRequirement | null;
}
export interface KybPrincipal { name: string; dob: string; role?: string; ownership_pct?: number }
export interface KybScreening { person_id: string; pep: boolean; sanction_hit: boolean }
export interface KybBiz {
  id: string; employer_id: string; name: string; rc_number: string; tin: string;
  directors: KybPrincipal[]; ubos: KybPrincipal[]; doc_refs: string[];
  screening: KybScreening[]; risk_score: number; risk_flags: string[];
  status: 'PENDING' | 'VERIFIED' | 'MANUAL_REVIEW' | 'REJECTED';
  case_id?: string; created_at: string; submitted_by?: string; reviewed_by?: string; review_note?: string;
}
export interface KybInput {
  employer_id: string; name: string; rc_number: string; tin: string;
  directors: { name: string; dob: string; role: string }[];
  ubos: { name: string; dob: string; ownership_pct: number }[];
  doc_refs: string[];
}

// ---- Wave 15 Track B: accrued-rights valuation contract ----
export interface AccruedParams {
  accrual_rate_mille: number; salary_escalation_bps: number; discount_bps: number;
  retirement_age: number; life_expectancy_years: number;
}
export interface AccruedFactors {
  annuity_factor_mille: number; escalation_factor_mille: number; discount_factor_mille: number;
}
export interface AccruedRight {
  tenant_id: string; run_id: string; member_ref: string;
  dob: string; hire_date: string; transition_date: string;
  terminal_annual_salary_kobo: number; service_years_mille: number;
  annual_pension_kobo: number; accrued_kobo: number; redeemed_kobo: number;
  factors: AccruedFactors;
}
// Run statuses: COMPUTED -> REVIEWED -> SUBMITTED (terminal; the only
// status the RBBRFA Outstanding liability seam counts).
export interface AccruedRun {
  tenant_id: string; id: string; employer_id: string; params: AccruedParams;
  status: 'COMPUTED' | 'REVIEWED' | 'SUBMITTED';
  members: number; total_accrued_kobo: number;
  computed_by: string; computed_at: string;
  reviewed_by?: string; reviewed_at?: string; submitted_at?: string; notes?: string;
}
export interface AccruedCreateRow {
  member_ref: string; dob: string; hire_date: string; transition_date: string;
  terminal_annual_salary_kobo: number;
}
export interface AccruedCreateInput {
  employer_id: string; notes?: string; params: AccruedParams; rows: AccruedCreateRow[];
}
// RBBRFA funded-status projection (GET /api/v1/bond-funds/{employerId}).
export interface BondFundStatus {
  tenant_id: string; employer_id: string; status: string;
  opened_at: string; closed_at?: string;
  balance_kobo: number; total_allocated_kobo: number; total_redeemed_kobo: number;
  allocations: number; redemptions: number;
  liability_verified: boolean; outstanding_liability_kobo?: number;
  funded_ratio_mille?: number; underfunded: boolean; liability_note?: string;
}

// ---- Wave 15 Track C: ISPO contract ----
// Instrument statuses: ACTIVE (at most one per employer), SUSPENDED,
// REVOKED (terminal — superseded or staff-revoked).
export interface IspoInstrument {
  tenant_id: string; id: string; employer_id: string; issuer_ref: string;
  kind: 'FIXED_AMOUNT' | 'SCHEDULE_LINKED';
  amount_kobo?: number; payroll_schedule_ref?: string;
  status: 'ACTIVE' | 'SUSPENDED' | 'REVOKED';
  signed_on: string; effective_from: string; revoked_on?: string;
  registered_by?: string; created_at: string; updated_at: string;
}
export interface IspoDeduction {
  tenant_id: string; instrument_id: string; period: string;
  expected_kobo: number; executed_kobo: number;
  status: 'EXPECTED' | 'EXECUTED' | 'PARTIAL' | 'SHORTFALL' | 'WAIVED';
  executed_at?: string; ledger_ref?: string; shortfall_reason?: string;
  waived_by?: string; created_at: string; updated_at: string;
}
export interface IspoRegisterInput {
  employer_id: string; issuer_ref: string; kind: 'FIXED_AMOUNT' | 'SCHEDULE_LINKED';
  amount_kobo?: number; payroll_schedule_ref?: string;
  signed_on: string; effective_from: string;
}
// ComplianceReport: the per-mille score over the UNEXCUSED deductions
// (waived periods excused, EXPECTED not yet due); full execution = 1000,
// partial = half credit. SHORTFALL counts flag ISPO-provenance arrears
// for the PRA s.11 penalty path.
export interface IspoComplianceReport {
  employer_id: string; from_period: string; to_period: string;
  periods: number; executed: number; partial: number; shortfall: number; waived: number;
  compliance_mille: number;
}

export const naira = (kobo: number) => (kobo / 100).toLocaleString('en-NG', { style: 'currency', currency: 'NGN' });
