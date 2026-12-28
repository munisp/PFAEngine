import { useState } from 'react'
import { Api, ApiError } from '../api'
import type { SignUpResponse } from '../api'
import { fundName } from '../fund'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'

interface Props {
  locale: Locale;
  onSession: (session: Session) => void;
  /** Shown above the form, e.g. "your session has ended". */
  notice?: string;
}

// Member sign-in: RSA PIN + password through identity-svc (POST /v1/login),
// then a balance read with the issued token confirms the RSA exists under
// this administrator. Every later API call carries the token (strict auth).
//
// New members can open an account here (POST /api/v1/signup): the NIN is
// checked, the pension account is opened in the fund for their age and a
// member-only sign-in is created with the password they choose. A NIN that
// is already registered is refused.
export default function Login({ locale, onSession, notice }: Props) {
  const [mode, setMode] = useState<'login' | 'new'>('login')
  const [tenantId, setTenantId] = useState('demo-pfa')
  const [editTenant, setEditTenant] = useState(false)
  const [pin, setPin] = useState('')
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [su, setSu] = useState({ full_name: '', dob: '', phone: '', email: '', nin: '', password: '', password2: '', consent: false })
  const [made, setMade] = useState<SignUpResponse>()

  async function signIn(ev: React.FormEvent) {
    ev.preventDefault()
    setBusy(true)
    setError('')
    const tenant = tenantId.trim()
    const rsaPin = pin.trim()
    try {
      const anon = new Api('', tenant)
      const token = await anon.signIn(rsaPin, password)
      const api = new Api('', tenant, token)
      const { data } = await api.balance(rsaPin)
      setPassword('')
      onSession({ memberId: data.member_id, name: '', phone: '', tenantId: tenant, token })
    } catch (e) {
      const status = e instanceof ApiError ? e.status : 0
      setError(t(locale, status === 401 || status === 403 ? 'login.failed' : status === 404 ? 'login.no_rsa' : 'error.load'))
    } finally {
      setBusy(false)
    }
  }

  async function signUp(ev: React.FormEvent) {
    ev.preventDefault()
    setError('')
    if (su.password !== su.password2) { setError(t(locale, 'onboard.mismatch')); return }
    setBusy(true)
    try {
      const r = await new Api('', tenantId.trim()).signUp({
        full_name: su.full_name.trim(), dob: su.dob, phone: su.phone.trim(),
        email: su.email.trim() || undefined, nin: su.nin.trim(), password: su.password, consent: su.consent,
      })
      setMade(r)
    } catch (e) {
      const status = e instanceof ApiError ? e.status : 0
      setError(t(locale, status === 409 ? 'onboard.exists' : status === 422 ? 'onboard.kyc_failed' : status === 429 ? 'onboard.limited' : 'error.load'))
    } finally {
      setBusy(false)
    }
  }

  async function enterAfterSignUp() {
    if (!made) return
    setBusy(true)
    setError('')
    try {
      const tenant = tenantId.trim()
      const token = await new Api('', tenant).signIn(made.username, su.password)
      setSu({ ...su, password: '', password2: '' })
      onSession({ memberId: made.member_id, name: made.full_name, phone: '', tenantId: tenant, token })
    } catch {
      setError(t(locale, 'login.failed'))
      setMode('login'); setPin(made.username); setMade(undefined)
    } finally {
      setBusy(false)
    }
  }

  const tenantField = editTenant || !tenantId.trim() ? (
    <label>
      {t(locale, 'login.tenant')}
      <input value={tenantId} onChange={(e) => setTenantId(e.target.value)} required
        autoComplete="organization" aria-describedby="tenant-help" />
      <span className="field-help" id="tenant-help">{t(locale, 'login.tenant_help')}</span>
    </label>
  ) : (
    <p className="tenant-line">
      <span>{t(locale, 'login.tenant_short')}: <strong>{tenantId}</strong></span>
      <button type="button" className="ghost" onClick={() => setEditTenant(true)}>
        {t(locale, 'login.tenant_change')}
      </button>
    </p>
  )

  return (
    <div className="card view-enter">
      <h2 className="page-title">{mode === 'login' ? t(locale, 'login.title') : t(locale, 'onboard.title')}</h2>
      {mode === 'login' && <p className="muted">{t(locale, 'app.tagline')}</p>}
      {notice && !error && <div className="banner" role="status">{notice}</div>}
      {error && <div className="banner" role="alert" aria-live="assertive">{error}</div>}
      {mode === 'login' ? (
        <form onSubmit={signIn}>
          {tenantField}
          <label>
            {t(locale, 'login.rsa_pin')}
            <input value={pin} onChange={(e) => setPin(e.target.value)} autoComplete="username"
              autoCapitalize="none" spellCheck={false} required />
          </label>
          <label>
            {t(locale, 'login.password')}
            <input value={password} onChange={(e) => setPassword(e.target.value)} type="password"
              autoComplete="current-password" required />
          </label>
          <button className="primary" type="submit" disabled={busy || !pin.trim() || !password}>
            {busy ? t(locale, 'common.loading') : t(locale, 'login.submit')}
          </button>
          <button className="ghost" type="button" onClick={() => setMode('new')}>
            {t(locale, 'login.onboard_cta')}
          </button>
        </form>
      ) : made ? (
        <div role="status">
          <p className="ok-line">{t(locale, 'onboard.done')}</p>
          <dl className="facts">
            <dt>{t(locale, 'onboard.username')}</dt><dd><strong>{made.username}</strong></dd>
            <dt>{t(locale, 'onboard.fund')}</dt><dd>{fundName(made.fund_id)}</dd>
          </dl>
          <p className="muted">{t(locale, 'onboard.username_help')}</p>
          <button className="primary" type="button" disabled={busy} onClick={() => void enterAfterSignUp()}>
            {busy ? t(locale, 'common.loading') : t(locale, 'onboard.continue')}
          </button>
        </div>
      ) : (
        <form onSubmit={signUp}>
          <p className="muted">{t(locale, 'onboard.intro')}</p>
          <label>{t(locale, 'onboard.full_name')}
            <input value={su.full_name} onChange={(e) => setSu({ ...su, full_name: e.target.value })} autoComplete="name" required />
          </label>
          <label>{t(locale, 'onboard.dob')}
            <input type="date" value={su.dob} onChange={(e) => setSu({ ...su, dob: e.target.value })} autoComplete="bday" required />
          </label>
          <label>{t(locale, 'onboard.phone')}
            <input inputMode="tel" value={su.phone} onChange={(e) => setSu({ ...su, phone: e.target.value })} autoComplete="tel" required />
          </label>
          <label>{t(locale, 'onboard.email')}
            <input type="email" value={su.email} onChange={(e) => setSu({ ...su, email: e.target.value })} autoComplete="email" />
          </label>
          <label>{t(locale, 'onboard.nin')}
            <input inputMode="numeric" pattern="[0-9]{11}" value={su.nin} onChange={(e) => setSu({ ...su, nin: e.target.value })} autoComplete="off" required />
          </label>
          <label>{t(locale, 'onboard.password')}
            <input type="password" minLength={8} value={su.password} onChange={(e) => setSu({ ...su, password: e.target.value })} autoComplete="new-password" required />
          </label>
          <label>{t(locale, 'onboard.password2')}
            <input type="password" minLength={8} value={su.password2} onChange={(e) => setSu({ ...su, password2: e.target.value })} autoComplete="new-password" required />
          </label>
          <label className="check">
            <input type="checkbox" checked={su.consent} onChange={(e) => setSu({ ...su, consent: e.target.checked })} required />
            <span>{t(locale, 'onboard.consent')}</span>
          </label>
          <button className="primary" type="submit" disabled={busy || !su.consent}>
            {busy ? t(locale, 'onboard.checking') : t(locale, 'onboard.submit')}
          </button>
          <p className="muted">{t(locale, 'onboard.branch_alt')}</p>
          <button className="ghost" type="button" onClick={() => setMode('login')}>
            {t(locale, 'onboard.login_cta')}
          </button>
        </form>
      )}
    </div>
  )
}
