import { lazy, Suspense, useEffect, useState } from 'react';
import { Api } from './api';
import { ErrMsg, humanApiErr, Loading, parseApiErr } from './ui';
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
import LegacyIngest from './views/LegacyIngest';
import EmployerCompliance from './views/EmployerCompliance';
import AccruedRights from './views/AccruedRights';
import IspoAdmin from './views/IspoAdmin';
import UnionAdmin from './views/UnionAdmin';
import DiasporaOps from './views/DiasporaOps';
import NewMember from './views/NewMember';
import EmployerOnboarding from './views/EmployerOnboarding';
import SectionBoundary from './SectionBoundary';

// The map pulls in MapLibre (~1 MB); load it only when the Map section opens.
const BranchMap = lazy(() => import('./views/BranchMap'));

type View = 'recon' | 'claims' | 'audit' | 'fraud' | 'agents' | 'compliance' | 'cases' | 'crm' | 'kycops' | 'verification' | 'docreview' | 'content' | 'branches' | 'fundsnav' | 'analytics' | 'branchmap' | 'legingest' | 'empcomp' | 'accrued' | 'ispo' | 'newmember' | 'emponb' | 'unions' | 'diaspora';

// Sections grouped by the job staff are doing, in plain words.
const NAV_GROUPS: { title: string; items: { id: View; label: string }[] }[] = [
  { title: 'Members', items: [
    { id: 'newmember', label: 'New member' },
    { id: 'cases', label: 'Cases' },
    { id: 'crm', label: 'CRM' },
    { id: 'kycops', label: 'Identity checks' },
    { id: 'verification', label: 'Verification' },
    { id: 'docreview', label: 'Documents' },
  ] },
  { title: 'Money', items: [
    { id: 'recon', label: 'Reconciliation' },
    { id: 'claims', label: 'Claims' },
    { id: 'fundsnav', label: 'Funds' },
    { id: 'accrued', label: 'Accrued rights' },
    { id: 'ispo', label: 'Standing payment orders' },
    { id: 'unions', label: 'Union micropension' },
    { id: 'diaspora', label: 'Diaspora remittances' },
  ] },
  { title: 'Employers', items: [
    { id: 'emponb', label: 'Employer onboarding' },
    { id: 'empcomp', label: 'Employer compliance' },
    { id: 'legingest', label: 'Legacy data import' },
  ] },
  { title: 'Risk and audit', items: [
    { id: 'fraud', label: 'Fraud cases' },
    { id: 'compliance', label: 'Compliance' },
    { id: 'audit', label: 'Audit export' },
  ] },
  { title: 'Network', items: [
    { id: 'branches', label: 'Branches' },
    { id: 'branchmap', label: 'Branch map' },
    { id: 'agents', label: 'Agents' },
    { id: 'content', label: 'Content' },
  ] },
  { title: 'Insight', items: [
    { id: 'analytics', label: 'Reports' },
  ] },
];
const NAV = NAV_GROUPS.flatMap(g => g.items);
const VIEW_IDS = NAV.map(n => n.id);

/** Each section has a real URL (/cases, /recon, …) so links, refresh and
    the back button behave. The token stays in memory only (unchanged), so a
    refresh asks for sign-in again — then returns to the same section. */
function viewFromPath(pathname: string): View {
  const seg = pathname.replace(/^\/+|\/+$/g, '').split('/')[0];
  return (VIEW_IDS as string[]).includes(seg) ? (seg as View) : 'cases';
}

// Staff operations portal: reconciliation exceptions, claims maker-checker,
// audit export (dual control) — the compliance cockpit (BR-09, FR-502).
export default function App() {
  const [tenantId, setTenantId] = useState('demo-pfa');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [totp, setTotp] = useState('');
  const [token, setToken] = useState<string>();
  const [view, setViewState] = useState<View>(() => viewFromPath(window.location.pathname));
  const [menuOpen, setMenuOpen] = useState(false);

  function setView(next: View) {
    if (next !== view) window.history.pushState({}, '', `/${next}`);
    setViewState(next);
    setMenuOpen(false);
  }
  useEffect(() => {
    const onPop = () => setViewState(viewFromPath(window.location.pathname));
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, []);
  useEffect(() => {
    const label = NAV.find(n => n.id === view)?.label ?? '';
    document.title = token ? `${label} · Pension operations` : 'Sign in · Pension operations';
  }, [view, token]);

  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  function signOut(message = '') {
    setToken(undefined);
    setPassword('');
    setTotp('');
    setError(message);
  }
  useEffect(() => {
    const onEnded = () => signOut('Your session has ended. Sign in again to carry on where you were.');
    window.addEventListener('pfa:session-ended', onEnded);
    return () => window.removeEventListener('pfa:session-ended', onEnded);
  }, []);

  const api = new Api(import.meta.env.VITE_API_BASE ?? 'http://localhost:8080', tenantId, token);

  async function doLogin(ev?: React.FormEvent) {
    ev?.preventDefault();
    if (!email || !password) return;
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
        <form className="login-card" onSubmit={e => void doLogin(e)}>
          <div className="login-brand">
            <span className="brand-mark" aria-hidden="true" />
            <span>Pension operations</span>
          </div>
          <h1>Staff sign in</h1>
          <label>
            Email
            <input type="email" value={email} onChange={e => setEmail(e.target.value)} autoComplete="username" required />
          </label>
          <label>
            Password
            <input type="password" value={password} onChange={e => setPassword(e.target.value)} autoComplete="current-password" required />
          </label>
          <label>
            Authenticator code <span className="optional">if you have set one up</span>
            <input value={totp} onChange={e => setTotp(e.target.value)} inputMode="numeric" autoComplete="one-time-code" maxLength={8} />
          </label>
          <details className="org-code">
            <summary>Organisation: <strong>{tenantId || 'not set'}</strong></summary>
            <label>
              Organisation code
              <input value={tenantId} onChange={e => setTenantId(e.target.value)} autoComplete="organization" required />
            </label>
          </details>
          <button className="primary" type="submit" disabled={busy || !email || !password}>
            {busy ? 'Signing in…' : 'Sign in'}
          </button>
          <ErrMsg msg={error} />
        </form>
      </main>
    );
  }

  const current = NAV.find(n => n.id === view);
  const nav = (
    <nav className="side-nav" id="side-nav" aria-label="Portal sections">
      {NAV_GROUPS.map(g => (
        <div className="nav-group" key={g.title}>
          <p className="nav-group-title">{g.title}</p>
          {g.items.map(n => (
            <a
              key={n.id}
              href={`/${n.id}`}
              className={view === n.id ? 'active' : undefined}
              aria-current={view === n.id ? 'page' : undefined}
              onClick={e => { e.preventDefault(); setView(n.id); }}
            >
              {n.label}
            </a>
          ))}
        </div>
      ))}
    </nav>
  );

  return (
    <div className={menuOpen ? 'app menu-open' : 'app'}>
      <header className="topbar">
        <button
          type="button"
          className="menu-toggle"
          aria-expanded={menuOpen}
          aria-controls="side-nav"
          onClick={() => setMenuOpen(o => !o)}
        >
          Menu
        </button>
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Pension operations</span>
          <span className="tenant">{tenantId}</span>
        </div>
        <div className="topbar-user">
          <span className="user-email">{email}</span>
          <button type="button" onClick={() => signOut()}>Sign out</button>
        </div>
      </header>
      {nav}
      <main className="shell" aria-label={current?.label}>
      <SectionBoundary key={view} name={current?.label ?? 'This section'}>
      <Suspense fallback={<Loading label="Loading the map…" />}>
      {view === 'cases' && <Cases api={api} />}
      {view === 'crm' && <CRM api={api} />}
      {view === 'newmember' && <NewMember api={api} />}
      {view === 'emponb' && <EmployerOnboarding api={api} />}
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
      {view === 'unions' && <UnionAdmin api={api} />}
      {view === 'diaspora' && <DiasporaOps api={api} />}
      </Suspense>
      </SectionBoundary>
      </main>
    </div>
  );
}
