import { useState } from 'react';
import { Api } from './api';
import { ErrMsg, humanApiErr, parseApiErr } from './ui';
import ReconQueue from './views/ReconQueue';
import ClaimsQueue from './views/ClaimsQueue';
import AuditExport from './views/AuditExport';
import FraudCases from './views/FraudCases';
import Agents from './views/Agents';
import Compliance from './views/Compliance';
import Cases from './views/Cases';
import CRM from './views/CRM';
import KycOps from './views/KycOps';
import VerificationOps from './views/VerificationOps';
import DocReview from './views/DocReview';
import Content from './views/Content';
import Branches from './views/Branches';
import Funds from './views/Funds';
import Analytics from './views/Analytics';
import BranchMap from './views/BranchMap';
import LegacyIngest from './views/LegacyIngest';
import EmployerCompliance from './views/EmployerCompliance';
import AccruedRights from './views/AccruedRights';
import IspoAdmin from './views/IspoAdmin';

type View = 'recon' | 'claims' | 'audit' | 'fraud' | 'agents' | 'compliance' | 'cases' | 'crm' | 'kycops' | 'verification' | 'docreview' | 'content' | 'branches' | 'fundsnav' | 'analytics' | 'branchmap' | 'legingest' | 'empcomp' | 'accrued' | 'ispo';

const NAV: { id: View; label: string }[] = [
  { id: 'cases', label: 'Cases' },
  { id: 'crm', label: 'CRM' },
  { id: 'kycops', label: 'KYC/KYB' },
  { id: 'verification', label: 'Verification' },
  { id: 'docreview', label: 'Documents' },
  { id: 'content', label: 'Content' },
  { id: 'branches', label: 'Branches' },
  { id: 'fundsnav', label: 'Funds' },
  { id: 'analytics', label: 'Analytics' },
  { id: 'branchmap', label: 'Map' },
  { id: 'recon', label: 'Reconciliation' },
  { id: 'claims', label: 'Claims' },
  { id: 'audit', label: 'Audit export' },
  { id: 'fraud', label: 'Fraud cases' },
  { id: 'agents', label: 'Agents' },
  { id: 'compliance', label: 'Compliance' },
  { id: 'legingest', label: 'Legacy ingest' },
  { id: 'empcomp', label: 'Employer compliance' },
  { id: 'accrued', label: 'Accrued rights' },
  { id: 'ispo', label: 'ISPO' },
];

// Staff operations portal: reconciliation exceptions, claims maker-checker,
// audit export (dual control) — the compliance cockpit (BR-09, FR-502).
export default function App() {
  const [tenantId, setTenantId] = useState('demo-pfa');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [totp, setTotp] = useState('');
  const [token, setToken] = useState<string>();
  const [view, setView] = useState<View>('cases');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const api = new Api(import.meta.env.VITE_API_BASE ?? 'http://localhost:8080', tenantId, token);

  async function doLogin() {
    setBusy(true);
    try {
      const r = await api.login(email, password, totp);
      setToken(r.token);
      setError('');
    } catch (e) {
      // 401 is the normal "wrong details" path — say so in human words;
      // anything else is a service problem.
      setError(parseApiErr(e).status === 401
        ? 'Those details were not accepted — check your email, password and TOTP code, then try again.'
        : humanApiErr(e));
    } finally {
      setBusy(false);
    }
  }

  if (!token) {
    return (
      <main className="login-shell">
        <div className="login-card">
          <h1>PFAEngine Staff</h1>
          <p className="muted">Sign in with your staff credentials.</p>
          <label>
            Tenant
            <input value={tenantId} onChange={e => setTenantId(e.target.value)} autoComplete="organization" />
          </label>
          <label>
            Email
            <input value={email} onChange={e => setEmail(e.target.value)} autoComplete="username" />
          </label>
          <label>
            Password
            <input type="password" value={password} onChange={e => setPassword(e.target.value)} autoComplete="current-password" />
          </label>
          <label>
            TOTP (if enrolled)
            <input value={totp} onChange={e => setTotp(e.target.value)} inputMode="numeric" autoComplete="one-time-code" />
          </label>
          <button className="primary" disabled={busy || !email || !password} onClick={() => void doLogin()}>
            {busy ? 'Signing in…' : 'Sign in'}
          </button>
          <ErrMsg msg={error} />
        </div>
      </main>
    );
  }

  return (
    <main className="shell">
      <header className="topbar">
        <h1>PFAEngine Ops <span className="tenant">· {tenantId}</span></h1>
        <nav className="staff-nav" aria-label="Portal sections">
          {NAV.map(n => (
            <button
              key={n.id}
              type="button"
              className={view === n.id ? 'active' : undefined}
              aria-current={view === n.id ? 'page' : undefined}
              onClick={() => setView(n.id)}
            >
              {n.label}
            </button>
          ))}
        </nav>
      </header>
      {view === 'cases' && <Cases api={api} />}
      {view === 'crm' && <CRM api={api} />}
      {view === 'kycops' && <KycOps api={api} />}
      {view === 'verification' && <VerificationOps api={api} />}
      {view === 'docreview' && <DocReview api={api} />}
      {view === 'content' && <Content api={api} />}
      {view === 'branches' && <Branches api={api} />}
      {view === 'fundsnav' && <Funds api={api} />}
      {view === 'analytics' && <Analytics api={api} />}
      {view === 'branchmap' && <BranchMap api={api} />}
      {view === 'recon' && <ReconQueue api={api} />}
      {view === 'claims' && <ClaimsQueue api={api} />}
      {view === 'audit' && <AuditExport api={api} />}
      {view === 'fraud' && <FraudCases api={api} />}
      {view === 'agents' && <Agents api={api} />}
      {view === 'compliance' && <Compliance api={api} />}
      {view === 'legingest' && <LegacyIngest api={api} />}
      {view === 'empcomp' && <EmployerCompliance api={api} />}
      {view === 'accrued' && <AccruedRights api={api} />}
      {view === 'ispo' && <IspoAdmin api={api} />}
    </main>
  );
}
