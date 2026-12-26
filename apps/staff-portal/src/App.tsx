import { useState } from 'react';
import { Api } from './api';
import ReconQueue from './views/ReconQueue';
import ClaimsQueue from './views/ClaimsQueue';
import AuditExport from './views/AuditExport';
import FraudCases from './views/FraudCases';
import Agents from './views/Agents';
import Compliance from './views/Compliance';
import Cases from './views/Cases';
import CRM from './views/CRM';
import KycOps from './views/KycOps';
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

// Staff operations portal: reconciliation exceptions, claims maker-checker,
// audit export (dual control) — the compliance cockpit (BR-09, FR-502).
export default function App() {
  const [tenantId, setTenantId] = useState('demo-pfa');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [totp, setTotp] = useState('');
  const [token, setToken] = useState<string>();
  const [view, setView] = useState<'recon' | 'claims' | 'audit' | 'fraud' | 'agents' | 'compliance' | 'cases' | 'crm' | 'kycops' | 'docreview' | 'content' | 'branches' | 'fundsnav' | 'analytics' | 'branchmap' | 'legingest' | 'empcomp' | 'accrued' | 'ispo'>('cases');
  const [error, setError] = useState('');

  const api = new Api(import.meta.env.VITE_API_BASE ?? 'http://localhost:8080', tenantId, token);

  async function doLogin() {
    try {
      const r = await api.login(email, password, totp);
      setToken(r.token);
      setError('');
    } catch (e) {
      setError(String(e));
    }
  }

  if (!token) {
    return (
      <main style={{ maxWidth: 360, margin: '10vh auto', fontFamily: 'system-ui' }}>
        <h1>PFAEngine Staff</h1>
        <p>Tenant</p>
        <input value={tenantId} onChange={e => setTenantId(e.target.value)} style={{ width: '100%' }} />
        <p>Email</p>
        <input value={email} onChange={e => setEmail(e.target.value)} style={{ width: '100%' }} />
        <p>Password</p>
        <input type="password" value={password} onChange={e => setPassword(e.target.value)} style={{ width: '100%' }} />
        <p>TOTP (if enrolled)</p>
        <input value={totp} onChange={e => setTotp(e.target.value)} style={{ width: '100%' }} />
        <button onClick={doLogin} style={{ marginTop: 16, width: '100%' }}>Sign in</button>
        {error && <p style={{ color: 'crimson' }}>{error}</p>}
      </main>
    );
  }

  return (
    <main style={{ maxWidth: 960, margin: '24px auto', fontFamily: 'system-ui' }}>
      <header style={{ display: 'flex', gap: 16, alignItems: 'baseline' }}>
        <h1>PFAEngine Ops — {tenantId}</h1>
        <nav style={{ display: 'flex', gap: 8 }}>
          <button onClick={() => setView('cases')}>Cases</button>
          <button onClick={() => setView('crm')}>CRM</button>
          <button onClick={() => setView('kycops')}>KYC/KYB</button>
          <button onClick={() => setView('docreview')}>Documents</button>
          <button onClick={() => setView('content')}>Content</button>
          <button onClick={() => setView('branches')}>Branches</button>
          <button onClick={() => setView('fundsnav')}>Funds</button>
          <button onClick={() => setView('analytics')}>Analytics</button>
          <button onClick={() => setView('branchmap')}>Map</button>
          <button onClick={() => setView('recon')}>Reconciliation</button>
          <button onClick={() => setView('claims')}>Claims</button>
          <button onClick={() => setView('audit')}>Audit export</button>
          <button onClick={() => setView('fraud')}>Fraud cases</button>
          <button onClick={() => setView('agents')}>Agents</button>
          <button onClick={() => setView('compliance')}>Compliance</button>
          <button onClick={() => setView('legingest')}>Legacy ingest</button>
          <button onClick={() => setView('empcomp')}>Employer compliance</button>
          <button onClick={() => setView('accrued')}>Accrued rights</button>
          <button onClick={() => setView('ispo')}>ISPO</button>
        </nav>
      </header>
      {view === 'cases' && <Cases api={api} />}
      {view === 'crm' && <CRM api={api} />}
      {view === 'kycops' && <KycOps api={api} />}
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
