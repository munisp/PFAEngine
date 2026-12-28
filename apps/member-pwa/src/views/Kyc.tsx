import { useCallback, useEffect, useRef, useState } from 'react'
import type { Api, DocKind, EkycSession, MemberDoc, VerificationStatus } from '../api'
import { readSnapshot, writeSnapshot } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { Celebrate, EmptyState, ErrorState, OfflineBanner, SkeletonLines, haptic, useOnline, useReducedMotion } from '../ui'

interface Props { api: Api; session: Session; locale: Locale }

const DOC_KINDS: DocKind[] = [
  'PASSPORT_PHOTO',
  'NIN_SLIP',
  'ID_CARD',
  'PROOF_OF_ADDRESS',
  'BIRTH_CERTIFICATE',
  'EMPLOYMENT_LETTER',
]

const MAX_BYTES = 2 * 1024 * 1024
const STEP_KEYS = ['kyc.step.document', 'kyc.step.identity', 'kyc.step.selfie', 'kyc.step.result'] as const

function readAsDataURL(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result))
    reader.onerror = () => reject(reader.error)
    reader.readAsDataURL(file)
  })
}

/** stripPrefix turns a data URL into raw base64 for the API body. */
function stripPrefix(dataUrl: string): string {
  const i = dataUrl.indexOf(',')
  return i >= 0 ? dataUrl.slice(i + 1) : dataUrl
}

async function sha256Hex(file: File): Promise<string> {
  try {
    const buf = await file.arrayBuffer()
    const digest = await crypto.subtle.digest('SHA-256', buf)
    return Array.from(new Uint8Array(digest)).map((b) => b.toString(16).padStart(2, '0')).join('')
  } catch {
    return '' // non-secure context: server still accepts ref-only submissions
  }
}

/** scorePct normalises a 0–1 or 0–100 confidence score to a whole percent. */
function scorePct(score: number): number {
  return Math.round(score <= 1 ? score * 100 : score)
}

function humaniseFlag(flag: string): string {
  return flag.replace(/_/g, ' ').toLowerCase()
}

/** fmtSize renders a byte count as a human size (staff of copy: KB/MB). */
function fmtSize(bytes: number): string {
  if (bytes >= 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
  return `${Math.max(1, Math.ceil(bytes / 1024))} KB`
}

/** docChipStyle pairs the soft status tint with an AA-readable ink. */
function docChipStyle(status: string): React.CSSProperties {
  if (status === 'APPROVED') return { background: 'var(--ok-soft)', color: 'var(--ok)' }
  if (status === 'REJECTED') return { background: 'var(--warn-soft)', color: 'var(--warn)' }
  return { background: 'var(--accent-soft)', color: 'var(--accent)' }
}

/** StepRail: the progress bar + step chips. Completed steps get a tick, the
    current step is announced via aria-current, and the bar is a real
    progressbar for assistive tech. */
function StepRail({ locale, step }: { locale: Locale; step: 1 | 2 | 3 | 4 }) {
  return (
    <nav aria-label={t(locale, 'kyc.title')} style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
      <div
        className="progress"
        role="progressbar"
        aria-valuemin={1}
        aria-valuemax={4}
        aria-valuenow={step}
        aria-label={`${t(locale, 'kyc.step')} ${step} ${t(locale, 'kyc.of')} 4`}
      >
        <div style={{ width: `${(step / 4) * 100}%` }} />
      </div>
      <ol className="step-list">
        {STEP_KEYS.map((key, i) => {
          const n = i + 1
          const done = n < step
          const current = n === step
          return (
            <li
              key={key}
              className={`step ${current ? 'current' : done ? 'done' : 'upcoming'}`}
              aria-current={current ? 'step' : undefined}
            >
              {done ? `✓ ${t(locale, key)}` : t(locale, key)}
            </li>
          )
        })}
      </ol>
    </nav>
  )
}

/** FilePreview: the honest "here is what you picked" card with a thumbnail
    when an image preview is available, the file name and size, and a way to
    change one's mind before anything is uploaded. */
function FilePreview({ locale, file, dataUrl, onClear }: {
  locale: Locale;
  file: File;
  dataUrl: string;
  onClear: () => void;
}) {
  // Only image types get a visual thumbnail; a PDF preview would be noise.
  const thumb = file.type.startsWith('image/') ? dataUrl : ''
  return (
    <div
      className="row"
      style={{
        border: '1px solid var(--border)', borderRadius: 'var(--radius-lg)',
        padding: 'var(--space-3)', justifyContent: 'space-between',
      }}
    >
      {thumb ? (
        <img
          src={thumb}
          alt={t(locale, 'kyc.doc.preview_alt')}
          style={{ width: 56, height: 56, objectFit: 'cover', borderRadius: 'var(--radius-sm)' }}
        />
      ) : (
        <span aria-hidden="true" style={{ fontSize: '1.6rem' }}>📄</span>
      )}
      <div style={{ flex: 1, minWidth: 0 }}>
        <b style={{ display: 'block', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
          {file.name}
        </b>
        <span className="muted">{fmtSize(file.size)}</span>
      </div>
      <button type="button" className="ghost" onClick={() => { haptic(); onClear() }}>
        {t(locale, 'kyc.doc.change')}
      </button>
    </div>
  )
}

/** verifySnapKey scopes the SWR snapshot to the member. */
function verifySnapKey(memberId: string): string {
  return `pfa.verification.${memberId}`
}

/** verifyChipStyle pairs the soft status tint with an AA-readable ink —
    terminal-good states go green, anything needing a human goes amber,
    everything else stays accent. */
function verifyChipStyle(state: string): React.CSSProperties {
  if (['AUTO_APPROVE', 'APPROVED', 'VERIFIED', 'DECIDED'].includes(state)) {
    return { background: 'var(--ok-soft)', color: 'var(--ok)' }
  }
  if (['REJECT', 'REJECTED', 'OPEN'].includes(state)) {
    return { background: 'var(--warn-soft)', color: 'var(--warn)' }
  }
  return { background: 'var(--accent-soft)', color: 'var(--accent)' }
}

/** ekycStateLabel prefers translated words for known decisions; unfamiliar
    machine states fall back to a humanised label, never a raw enum dump. */
function ekycStateLabel(locale: Locale, kyc: NonNullable<VerificationStatus['kyc']>): string {
  switch (kyc.decision) {
    case 'AUTO_APPROVE': return t(locale, 'kyc.result.approved')
    case 'MANUAL_REVIEW': return t(locale, 'kyc.result.review')
    case 'REJECT': return t(locale, 'kyc.result.rejected')
    default: return humaniseFlag(kyc.state)
  }
}

/** VerificationPanel: the consolidated "what does verification want from
    me right now" card (Wave 30 event-trigger framework). It revalidates on
    mount over a stale-while-revalidate snapshot, so returning members see
    last-known status instantly — and every open trigger carries a human
    next step, never just a machine state. */
function VerificationPanel({ api, session, locale, onRenew }: Props & { onRenew: () => void }) {
  const snapKey = verifySnapKey(session.memberId)
  const [status, setStatus] = useState<VerificationStatus | null>(
    () => readSnapshot<VerificationStatus>(snapKey),
  )
  const [loading, setLoading] = useState(status === null)
  const [err, setErr] = useState('')

  const refresh = useCallback(async (): Promise<void> => {
    try {
      const r = await api.verificationStatus(session.memberId)
      setStatus(r.data)
      writeSnapshot(snapKey, r.data)
      setErr('')
    } catch {
      setErr(t(locale, 'state.error.body'))
    } finally {
      setLoading(false)
    }
  }, [api, locale, session.memberId, snapKey])

  useEffect(() => { void refresh() }, [refresh])

  const openTriggers = (status?.triggers ?? []).filter((tg) => tg.state === 'OPEN')
  const pairing = status?.liveness?.pairing_required === true

  return (
    <section className="card" aria-live="polite" aria-labelledby="kyc-verify-title">
      <h3 id="kyc-verify-title">{t(locale, 'kyc.verify.title')}</h3>
      {loading && (
        <div aria-busy="true" aria-label={t(locale, 'kyc.verify.loading')}>
          <SkeletonLines lines={2} />
        </div>
      )}
      {!loading && err && !status && (
        <ErrorState locale={locale} body={err} onRetry={() => void refresh()} />
      )}
      {status && (
        <>
          {status.kyc && (
            <p style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap', margin: '4px 0' }}>
              <span className="muted">{t(locale, 'kyc.verify.state')}:</span>
              <span className="badge" style={verifyChipStyle(status.kyc.decision || status.kyc.state)}>
                {ekycStateLabel(locale, status.kyc)}
              </span>
            </p>
          )}
          {(status.kyb ?? []).map((b) => (
            <p key={b.employer_id || b.name} style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap', margin: '4px 0' }}>
              <span className="muted">{t(locale, 'kyc.verify.kyb')}:</span>
              <b>{b.name}</b>
              <span className="badge" style={verifyChipStyle(b.status)}>{humaniseFlag(b.status)}</span>
            </p>
          ))}
          {openTriggers.map((tg) => {
            // Re-verification due: the engine re-opens a refresh-level eKYC
            // session when a document expires or a dormant member returns.
            if (tg.action === 'open_ekyc_session' && (tg.level === 'refresh' || tg.event === 'document.expiring')) {
              return (
                <div key={tg.id} className="banner" role="status"
                  style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: 8 }}>
                  <b>{t(locale, 'kyc.verify.reverify.title')}</b>
                  <span>{t(locale, 'kyc.verify.reverify.body')}</span>
                  <button type="button" className="primary" onClick={() => { haptic(); onRenew() }}>
                    {t(locale, 'kyc.verify.reverify.cta')}
                  </button>
                </div>
              )
            }
            if (tg.action === 'flag_device_review') {
              return (
                <div key={tg.id} className="banner" role="status">
                  <b>{t(locale, 'kyc.verify.device_review.title')}</b>
                  <span style={{ display: 'block', marginTop: 4 }}>{t(locale, 'kyc.verify.device_review.body')}</span>
                </div>
              )
            }
            // Other trigger kinds: plain words, never the system's action name.
            return (
              <div key={tg.id} className="banner" role="status">
                {t(locale, tg.action === 'open_ekyc_session' ? 'kyc.verify.started' : 'kyc.verify.other')}
              </div>
            )
          })}
          {pairing && (
            <p className="muted" role="status">{t(locale, 'kyc.verify.liveness_hint')}</p>
          )}
          {openTriggers.length === 0 && !pairing && (
            <EmptyState locale={locale} icon="✓" title={t(locale, 'kyc.verify.all_clear')} />
          )}
        </>
      )}
    </section>
  )
}

// KYC Center: the flagship eKYC stepper — document, identity, selfie
// (liveness + face match) and the final decision — plus the member's
// document wallet. This is a person's identity, so the copy stays
// dignity-first and honest about what happens to their photos, and every
// state (loading, in-review, rejected, verified) is designed, never raw.
export default function Kyc({ api, session, locale }: Props) {
  const [step, setStep] = useState<1 | 2 | 3 | 4>(1)
  const [ekyc, setEkyc] = useState<EkycSession | null>(null)
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const online = useOnline()
  const reduced = useReducedMotion()
  const stepRef = useRef<HTMLDivElement>(null)

  // Step 1 — document
  const [docKind, setDocKind] = useState<DocKind>('NIN_SLIP')
  const [docFile, setDocFile] = useState<File | null>(null)
  const [docDataUrl, setDocDataUrl] = useState('')
  const [tooLarge, setTooLarge] = useState(false)
  const [refOnly, setRefOnly] = useState(false)

  // Step 2 — identity
  const [nin, setNin] = useState('')
  const [bvn, setBvn] = useState('')
  const [name, setName] = useState(session.name)
  const [dob, setDob] = useState('')
  const [phone, setPhone] = useState(session.phone)

  // Step 3 — selfies
  const [frames, setFrames] = useState<string[]>([])

  // My documents
  const [docs, setDocs] = useState<MemberDoc[]>([])
  const [docsLoading, setDocsLoading] = useState(true)
  const [upKind, setUpKind] = useState<DocKind>('ID_CARD')
  const [upFile, setUpFile] = useState<File | null>(null)
  const [docMsg, setDocMsg] = useState('')
  const [docErr, setDocErr] = useState('')
  const [docBusy, setDocBusy] = useState(false)

  const refreshDocs = useCallback(async (): Promise<void> => {
    try {
      const r = await api.myDocuments(session.memberId)
      setDocs(r.data.documents ?? [])
    } catch { /* offline-first: keep stale list */ } finally {
      setDocsLoading(false)
    }
  }, [api, session.memberId])

  useEffect(() => { void refreshDocs() }, [refreshDocs])

  async function ensureSession(): Promise<EkycSession> {
    if (ekyc) return ekyc
    const s = (await api.ekycStart(session.memberId)).data
    setEkyc(s)
    return s
  }

  async function refreshEkyc(id: string): Promise<EkycSession> {
    const fresh = (await api.ekycGet(id)).data
    setEkyc(fresh)
    return fresh
  }

  async function onDocFile(ev: React.ChangeEvent<HTMLInputElement>): Promise<void> {
    const file = ev.target.files?.[0]
    if (!file) return
    setDocFile(file)
    setTooLarge(file.size > MAX_BYTES)
    setRefOnly(false)
    setDocDataUrl(file.size > MAX_BYTES ? '' : await readAsDataURL(file))
  }

  function clearDocFile(): void {
    setDocFile(null)
    setDocDataUrl('')
    setTooLarge(false)
    setRefOnly(false)
  }

  async function submitDoc(): Promise<void> {
    if (!docFile) return
    setBusy(true); setErr('')
    try {
      const s = await ensureSession()
      const useImage = !tooLarge && !refOnly && !!docDataUrl
      await api.ekycSubmitDocument(s.id, {
        kind: docKind,
        ref: docFile.name,
        image_b64: useImage ? stripPrefix(docDataUrl) : '',
        use_vlm: useImage,
      })
      await refreshEkyc(s.id)
      haptic()
      setStep(2)
    } catch { setErr(t(locale, 'state.error.body')) } finally { setBusy(false) }
  }

  async function submitIdentity(): Promise<void> {
    if (!ekyc || !/^\d{11}$/.test(nin)) return
    setBusy(true); setErr('')
    try {
      await api.ekycVerifyIdentity(ekyc.id, {
        nin,
        bvn: bvn.trim() || undefined,
        name: name.trim(),
        dob,
        phone: phone.trim(),
      })
      await refreshEkyc(ekyc.id)
      haptic()
      setStep(3)
    } catch { setErr(t(locale, 'state.error.body')) } finally { setBusy(false) }
  }

  async function onSelfie(ev: React.ChangeEvent<HTMLInputElement>): Promise<void> {
    const file = ev.target.files?.[0]
    if (!file || frames.length >= 3) return
    const dataUrl = await readAsDataURL(file)
    setFrames([...frames, dataUrl])
    ev.target.value = ''
  }

  async function submitBiometric(): Promise<void> {
    if (!ekyc || frames.length === 0) return
    setBusy(true); setErr('')
    try {
      await api.ekycSubmitBiometric(ekyc.id, frames.map(stripPrefix))
      await refreshEkyc(ekyc.id)
      haptic()
      setStep(4)
    } catch { setErr(t(locale, 'state.error.body')) } finally { setBusy(false) }
  }

  const decide = useCallback(async (): Promise<void> => {
    if (!ekyc) return
    setBusy(true); setErr('')
    try {
      const r = await api.ekycDecide(ekyc.id)
      setEkyc(r.data)
      if (r.data.decision === 'AUTO_APPROVE') haptic([10, 40, 10])
    } catch { setErr(t(locale, 'state.error.body')) } finally { setBusy(false) }
  }, [api, ekyc])

  useEffect(() => {
    if (step === 4 && ekyc && !ekyc.decision && !err) void decide()
    // decide is recreated when ekyc changes; err guards a failed auto-decide
    // so the member sees the retry instead of a hammering loop.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [step, ekyc, decide])

  /** restart begins a fresh verification after a rejection — the old
      session is dropped client-side and a new one opens on submit. */
  function restart(): void {
    setEkyc(null)
    setStep(1)
    clearDocFile()
    setFrames([])
    setErr('')
    haptic()
  }

  /** renewFromTrigger is the deep link from the verification panel's
      re-verification banner: it resets the stepper to step 1 and brings it
      into view (instantly under reduced-motion). */
  function renewFromTrigger(): void {
    restart()
    window.setTimeout(() => {
      stepRef.current?.scrollIntoView?.({
        behavior: reduced ? 'auto' : 'smooth',
        block: 'start',
      })
    }, 50)
  }

  async function submitExtraDoc(): Promise<void> {
    if (!upFile) return
    setDocBusy(true); setDocErr(''); setDocMsg('')
    try {
      await api.submitDocument({
        member_id: session.memberId,
        kind: upKind,
        filename: upFile.name,
        mime: upFile.type || 'application/octet-stream',
        size: upFile.size,
        ref: upFile.name,
        sha256: await sha256Hex(upFile),
      })
      haptic()
      setDocMsg(t(locale, 'kyc.docs.submitted'))
      setUpFile(null)
      await refreshDocs()
    } catch { setDocErr(t(locale, 'state.error.body')) } finally { setDocBusy(false) }
  }

  const unavailable = (ekyc?.risk_flags ?? []).some(
    (f) => f === 'doc_intel_unavailable' || f === 'biometrics_unavailable',
  )

  return (
    <main className="view">
      {!online && (
        <OfflineBanner locale={locale}>{t(locale, 'kyc.offline')}</OfflineBanner>
      )}
      <h2 className="page-title">{t(locale, 'kyc.title')}</h2>
      <p className="muted">{t(locale, 'kyc.intro')}</p>

      <VerificationPanel api={api} session={session} locale={locale} onRenew={renewFromTrigger} />

      <div ref={stepRef}>
      <StepRail locale={locale} step={step} />

      {step === 1 && (
        <section className="card" aria-labelledby="kyc-step1-title">
          <h3 id="kyc-step1-title">{t(locale, 'kyc.step')} 1 — {t(locale, 'kyc.step.document')}</h3>
          <label>
            {t(locale, 'kyc.doc.kind')}
            <select value={docKind} onChange={(e) => setDocKind(e.target.value as DocKind)}>
              {DOC_KINDS.map((k) => (
                <option key={k} value={k}>{t(locale, `kyc.kind.${k}`)}</option>
              ))}
            </select>
          </label>
          <p className="muted">{t(locale, 'kyc.doc.capture_hint')}</p>
          {!docFile && (
            <label>
              {t(locale, 'kyc.doc.capture')}
              <input type="file" accept="image/*,application/pdf" onChange={(e) => void onDocFile(e)} />
            </label>
          )}
          {docFile && (
            <FilePreview locale={locale} file={docFile} dataUrl={docDataUrl} onClear={clearDocFile} />
          )}
          {tooLarge && (
            <div className="banner">
              {t(locale, 'kyc.doc.too_large')}
              <label style={{ flexDirection: 'row', gap: 8, alignItems: 'center', marginTop: 6 }}>
                <input type="checkbox" checked={refOnly} onChange={(e) => setRefOnly(e.target.checked)} />
                {t(locale, 'kyc.doc.ref_only')}
              </label>
            </div>
          )}
          <p className="muted">{t(locale, 'kyc.doc.privacy')}</p>
          <button
            className="primary"
            type="button"
            onClick={() => void submitDoc()}
            disabled={busy || !online || !docFile || (tooLarge && !refOnly)}
          >
            {busy ? t(locale, 'common.loading') : t(locale, 'kyc.doc.submit')}
          </button>
          {err && <p className="err" role="alert">{err}</p>}
        </section>
      )}

      {step === 2 && (
        <section className="card" aria-labelledby="kyc-step2-title">
          <h3 id="kyc-step2-title">{t(locale, 'kyc.step')} 2 — {t(locale, 'kyc.step.identity')}</h3>
          <p className="muted">{t(locale, 'kyc.identity.intro')}</p>
          <label>
            {t(locale, 'kyc.identity.nin')}
            <input
              inputMode="numeric"
              maxLength={11}
              value={nin}
              aria-invalid={!!nin && !/^\d{11}$/.test(nin)}
              aria-describedby="kyc-nin-err"
              onChange={(e) => setNin(e.target.value)}
            />
          </label>
          {nin && !/^\d{11}$/.test(nin) && (
            <p className="err" id="kyc-nin-err">{t(locale, 'kyc.identity.nin_invalid')}</p>
          )}
          <label>
            {t(locale, 'kyc.identity.bvn')}
            <input inputMode="numeric" maxLength={11} value={bvn} onChange={(e) => setBvn(e.target.value)} />
          </label>
          <label>
            {t(locale, 'kyc.identity.name')}
            <input autoComplete="name" value={name} onChange={(e) => setName(e.target.value)} />
          </label>
          <label>
            {t(locale, 'kyc.identity.dob')}
            <input type="date" autoComplete="bday" value={dob} onChange={(e) => setDob(e.target.value)} />
          </label>
          <label>
            {t(locale, 'kyc.identity.phone')}
            <input inputMode="tel" autoComplete="tel" value={phone} onChange={(e) => setPhone(e.target.value)} />
          </label>
          <button
            className="primary"
            type="button"
            onClick={() => void submitIdentity()}
            disabled={busy || !online || !/^\d{11}$/.test(nin) || !name.trim() || !dob}
          >
            {busy ? t(locale, 'common.loading') : t(locale, 'kyc.identity.submit')}
          </button>
          {err && <p className="err" role="alert">{err}</p>}
        </section>
      )}

      {step === 3 && (
        <section className="card" aria-labelledby="kyc-step3-title">
          <h3 id="kyc-step3-title">{t(locale, 'kyc.step')} 3 — {t(locale, 'kyc.step.selfie')}</h3>
          <p className="muted">{t(locale, 'kyc.selfie.intro')}</p>
          <p className="muted">{t(locale, 'kyc.selfie.hint')}</p>
          {frames.length > 0 && (
            <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
              {frames.map((f, i) => (
                <div key={i} style={{ width: 84 }}>
                  <img
                    src={f}
                    alt={`${t(locale, 'kyc.step.selfie')} ${i + 1}`}
                    style={{ width: 84, height: 84, objectFit: 'cover', borderRadius: 12 }}
                  />
                  <button type="button" className="ghost" onClick={() => setFrames(frames.filter((_, j) => j !== i))}>
                    {t(locale, 'kyc.selfie.remove')}
                  </button>
                </div>
              ))}
            </div>
          )}
          {frames.length < 3 && (
            <label>
              {t(locale, 'kyc.selfie.capture')}
              <input type="file" accept="image/*" capture="user" onChange={(e) => void onSelfie(e)} />
            </label>
          )}
          <p className="muted">{t(locale, 'kyc.selfie.privacy')}</p>
          <button
            className="primary"
            type="button"
            onClick={() => void submitBiometric()}
            disabled={busy || !online || frames.length === 0}
          >
            {busy ? t(locale, 'common.loading') : t(locale, 'kyc.selfie.submit')}
          </button>
          {err && <p className="err" role="alert">{err}</p>}
        </section>
      )}

      {step === 4 && ekyc && (
        <section className="card" aria-live="polite" aria-labelledby="kyc-step4-title">
          <h3 id="kyc-step4-title">{t(locale, 'kyc.step')} 4 — {t(locale, 'kyc.step.result')}</h3>
          {!ekyc.decision && busy && (
            <>
              <p className="muted">{t(locale, 'kyc.result.checking')}</p>
              <SkeletonLines lines={3} />
            </>
          )}
          {!ekyc.decision && !busy && err && (
            <ErrorState locale={locale} body={err} onRetry={() => void decide()} />
          )}
          {!ekyc.decision && !busy && !err && (
            <button className="primary" type="button" onClick={() => void decide()}>
              {t(locale, 'kyc.result.check')}
            </button>
          )}
          {ekyc.decision === 'AUTO_APPROVE' && (
            <>
              <Celebrate>
                <span className="celebrate-badge">✓ {t(locale, 'kyc.result.approved')}</span>
              </Celebrate>
              <p className="muted">{t(locale, 'kyc.result.approved_body')}</p>
            </>
          )}
          {ekyc.decision === 'MANUAL_REVIEW' && (
            <EmptyState
              locale={locale}
              icon="◷"
              title={t(locale, 'kyc.result.review')}
              body={unavailable ? t(locale, 'kyc.result.unavailable') : t(locale, 'kyc.result.review_body')}
            />
          )}
          {ekyc.decision === 'MANUAL_REVIEW' && ekyc.case_id && (
            <p className="muted">{t(locale, 'kyc.result.case')}: {ekyc.case_id}</p>
          )}
          {ekyc.decision === 'REJECT' && (
            <>
              <span className="badge" style={{ background: 'var(--warn-soft)', color: 'var(--warn)' }}>
                {t(locale, 'kyc.result.rejected')}
              </span>
              <p className="muted">{t(locale, 'kyc.result.rejected_body')}</p>
              {(ekyc.risk_flags ?? []).length > 0 && (
                <p className="muted">
                  {t(locale, 'kyc.result.flags')}: {(ekyc.risk_flags ?? []).map(humaniseFlag).join(', ')}
                </p>
              )}
              <h3>{t(locale, 'kyc.result.next_steps')}</h3>
              <ol style={{ margin: 0, paddingLeft: '1.25rem', display: 'flex', flexDirection: 'column', gap: 6 }}>
                <li>{t(locale, 'kyc.result.next1')}</li>
                <li>{t(locale, 'kyc.result.next2')}</li>
                <li>{t(locale, 'kyc.result.next3')}</li>
              </ol>
              <button className="primary" type="button" onClick={restart}>
                {t(locale, 'kyc.result.try_again')}
              </button>
            </>
          )}
        </section>
      )}
      </div>

      {ekyc && (
        <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', fontSize: 12 }}>
          {ekyc.nin_verified && <span className="badge">✓ {t(locale, 'kyc.badge.nin')}</span>}
          {ekyc.bvn_verified && <span className="badge">✓ {t(locale, 'kyc.badge.bvn')}</span>}
          {ekyc.liveness_score > 0 && (
            <span className="badge">{t(locale, 'kyc.badge.liveness')} {scorePct(ekyc.liveness_score)}%</span>
          )}
          {ekyc.face_score > 0 && (
            <span className="badge">{t(locale, 'kyc.badge.face')} {scorePct(ekyc.face_score)}%</span>
          )}
        </div>
      )}

      <section className="card" aria-labelledby="kyc-docs-title">
        <h3 id="kyc-docs-title">{t(locale, 'kyc.docs.title')}</h3>
        <label>
          {t(locale, 'kyc.doc.kind')}
          <select value={upKind} onChange={(e) => setUpKind(e.target.value as DocKind)}>
            {DOC_KINDS.map((k) => (
              <option key={k} value={k}>{t(locale, `kyc.kind.${k}`)}</option>
            ))}
          </select>
        </label>
        <label>
          {t(locale, 'kyc.doc.file')}
          <input
            type="file"
            onChange={(e) => setUpFile(e.target.files?.[0] ?? null)}
          />
        </label>
        <button
          className="primary"
          type="button"
          onClick={() => void submitExtraDoc()}
          disabled={docBusy || !online || !upFile}
        >
          {docBusy ? t(locale, 'common.loading') : t(locale, 'kyc.docs.submit')}
        </button>
        {docMsg && <p className="ok" role="status">{docMsg}</p>}
        {docErr && <p className="err" role="alert">{docErr}</p>}

        {docsLoading ? (
          <div aria-busy="true" aria-label={t(locale, 'kyc.docs.loading')}>
            <SkeletonLines lines={2} />
          </div>
        ) : docs.length === 0 ? (
          <EmptyState
            locale={locale}
            icon="🗂"
            title={t(locale, 'kyc.docs.empty')}
          />
        ) : (
          <ul className="lesson-list">
            {docs.map((d) => (
              <li key={d.id}>
                <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8 }}>
                  <div>
                    <b>{t(locale, `kyc.kind.${d.kind}`)}</b>
                    <div className="muted" style={{ fontSize: 12 }}>
                      {d.filename} · {new Date(d.submitted_at).toLocaleDateString()}
                    </div>
                  </div>
                  <span style={{
                    alignSelf: 'center', fontSize: 12, fontWeight: 650,
                    padding: '2px 10px', borderRadius: 'var(--radius-pill)',
                    ...docChipStyle(d.status),
                  }}>
                    {t(locale, `kyc.status.${d.status}`)}
                  </span>
                </div>
                {d.review_note && <p style={{ fontSize: 13, margin: '4px 0' }}>{d.review_note}</p>}
              </li>
            ))}
          </ul>
        )}
      </section>
    </main>
  )
}
