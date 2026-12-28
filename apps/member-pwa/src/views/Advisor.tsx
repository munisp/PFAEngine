import { useEffect, useRef, useState } from 'react'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'

// Wave 33 Track 1: voice-first AI pension advisor chat view.
//
// Talks to cmd/member-svc POST /api/v1/advisor/chat (text) and
// POST /api/v1/advisor/voice (MediaRecorder audio, base64) with local
// fetch helpers — api.ts is untouched by design. The advisor engine is
// multilingual (en/pcm/yo/ha/ig); the language picker sets the reply
// language hint sent with each message. Voice requires the deployment's
// speech seam (ADVISOR_NLU_URL/WHISPER_URL); when it is not configured
// the server answers 503 VOICE_PROVIDER_UNSET and the mic shows an
// honest "voice unavailable" state while text keeps working.

interface Props { session: Session; locale: Locale }

type AdvisorLang = 'en' | 'pcm' | 'yo' | 'ha' | 'ig'

interface ChatMessage {
  role: 'member' | 'advisor'
  text: string
  intent?: string
  audioB64?: string
}

interface AdvisorReply {
  reply_text: string
  reply_audio_b64?: string
  intent: string
  lang: string
}

const ADVISOR_LANGS: { id: AdvisorLang; label: string }[] = [
  { id: 'en', label: 'English' },
  { id: 'pcm', label: 'Pidgin' },
  { id: 'yo', label: 'Yorùbá' },
  { id: 'ha', label: 'Hausa' },
  { id: 'ig', label: 'Igbo' },
]

// ---- local fetch helpers (deliberately NOT in api.ts) ----------------

function advisorHeaders(session: Session): Record<string, string> {
  return {
    'Content-Type': 'application/json',
    'X-Tenant-ID': session.tenantId,
    ...(session.token ? { Authorization: `Bearer ${session.token}` } : {}),
  }
}

async function advisorChat(session: Session, text: string, lang: AdvisorLang): Promise<AdvisorReply> {
  const res = await fetch('/api/v1/advisor/chat', {
    method: 'POST',
    headers: advisorHeaders(session),
    body: JSON.stringify({ member_id: session.memberId, text, lang }),
  })
  if (!res.ok) throw new Error(`chat failed: ${res.status}`)
  return (await res.json()) as AdvisorReply
}

async function advisorVoice(session: Session, audioB64: string, lang: AdvisorLang): Promise<AdvisorReply> {
  const res = await fetch('/api/v1/advisor/voice', {
    method: 'POST',
    headers: advisorHeaders(session),
    body: JSON.stringify({ member_id: session.memberId, audio_b64: audioB64, lang }),
  })
  if (!res.ok) {
    const body = await res.text()
    if (res.status === 503 && body.includes('VOICE_PROVIDER_UNSET')) {
      throw new Error('VOICE_PROVIDER_UNSET')
    }
    throw new Error(`voice failed: ${res.status}`)
  }
  return (await res.json()) as AdvisorReply
}

function blobToBase64(blob: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onloadend = () => {
      const dataUrl = String(reader.result || '')
      resolve(dataUrl.slice(dataUrl.indexOf(',') + 1))
    }
    reader.onerror = () => reject(new Error('audio read failed'))
    reader.readAsDataURL(blob)
  })
}

// ---- view ------------------------------------------------------------

export default function Advisor({ session, locale }: Props) {
  const [messages, setMessages] = useState<ChatMessage[]>([])
  const [input, setInput] = useState('')
  const [lang, setLang] = useState<AdvisorLang>(locale === 'pcm' ? 'pcm' : 'en')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [recording, setRecording] = useState(false)
  const [voiceUnavailable, setVoiceUnavailable] = useState(false)
  const recorderRef = useRef<MediaRecorder | null>(null)
  const chunksRef = useRef<Blob[]>([])
  const listRef = useRef<HTMLDivElement | null>(null)

  const micSupported =
    typeof navigator !== 'undefined' &&
    !!navigator.mediaDevices?.getUserMedia &&
    typeof MediaRecorder !== 'undefined'

  useEffect(() => {
    const el = listRef.current
    if (el && typeof el.scrollTo === 'function') {
      el.scrollTo({ top: el.scrollHeight })
    }
  }, [messages, busy])

  function pushAdvisorReply(reply: AdvisorReply): void {
    setMessages((m) => [...m, { role: 'advisor', text: reply.reply_text, intent: reply.intent, audioB64: reply.reply_audio_b64 }])
  }

  async function send(): Promise<void> {
    const text = input.trim()
    if (!text || busy) return
    setBusy(true); setErr('')
    setMessages((m) => [...m, { role: 'member', text }])
    setInput('')
    try {
      pushAdvisorReply(await advisorChat(session, text, lang))
    } catch {
      setErr(t(locale, 'advisor.error'))
    } finally { setBusy(false) }
  }

  async function toggleRecording(): Promise<void> {
    if (busy) return
    if (recording) {
      recorderRef.current?.stop()
      return
    }
    setErr('')
    try {
      const stream = await navigator.mediaDevices.getUserMedia({ audio: true })
      const rec = new MediaRecorder(stream)
      recorderRef.current = rec
      chunksRef.current = []
      rec.ondataavailable = (e: BlobEvent) => { if (e.data.size > 0) chunksRef.current.push(e.data) }
      rec.onstop = async () => {
        stream.getTracks().forEach((tr) => tr.stop())
        setRecording(false)
        const blob = new Blob(chunksRef.current, { type: rec.mimeType || 'audio/webm' })
        if (blob.size === 0) return
        setBusy(true)
        try {
          const audioB64 = await blobToBase64(blob)
          pushAdvisorReply(await advisorVoice(session, audioB64, lang))
        } catch (e) {
          if (e instanceof Error && e.message === 'VOICE_PROVIDER_UNSET') {
            setVoiceUnavailable(true)
            setErr(t(locale, 'advisor.voice_unavailable'))
          } else {
            setErr(t(locale, 'advisor.error'))
          }
        } finally { setBusy(false) }
      }
      rec.start()
      setRecording(true)
    } catch {
      setErr(t(locale, 'advisor.mic_denied'))
    }
  }

  function playAudio(audioB64: string): void {
    const audio = new Audio(`data:audio/mpeg;base64,${audioB64}`)
    void audio.play().catch(() => setErr(t(locale, 'advisor.error')))
  }

  return (
    <main className="view">
      <h2 className="page-title">{t(locale, 'advisor.title')}</h2>
      <p className="muted">{t(locale, 'advisor.blurb')}</p>

      <label className="field">
        {t(locale, 'advisor.language')}
        <select
          aria-label={t(locale, 'advisor.language')}
          value={lang}
          onChange={(e) => setLang(e.target.value as AdvisorLang)}
        >
          {ADVISOR_LANGS.map((l) => (
            <option key={l.id} value={l.id}>{l.label}</option>
          ))}
        </select>
      </label>

      <div
        ref={listRef}
        className="advisor-messages"
        role="log"
        aria-live="polite"
        aria-label={t(locale, 'advisor.title')}
        style={{ maxHeight: 320, overflowY: 'auto', display: 'flex', flexDirection: 'column', gap: 8, margin: '12px 0' }}
      >
        {messages.length === 0 && <p className="muted">{t(locale, 'advisor.empty')}</p>}
        {messages.map((m, i) => (
          <div key={i} className={m.role === 'member' ? 'advisor-msg member' : 'advisor-msg advisor'}>
            <p>{m.text}</p>
            {m.audioB64 && (
              <button type="button" className="chip" onClick={() => playAudio(m.audioB64!)}>
                {t(locale, 'advisor.play')}
              </button>
            )}
          </div>
        ))}
        {busy && <p className="muted" role="status">{t(locale, 'advisor.thinking')}</p>}
      </div>

      {err && <p className="error" role="alert">{err}</p>}

      <div className="advisor-input" style={{ display: 'flex', gap: 8 }}>
        <input
          type="text"
          aria-label={t(locale, 'advisor.input_label')}
          placeholder={t(locale, 'advisor.placeholder')}
          value={input}
          onChange={(e) => setInput(e.target.value)}
          onKeyDown={(e) => { if (e.key === 'Enter') void send() }}
          style={{ flex: 1 }}
        />
        <button type="button" onClick={() => void send()} disabled={busy || !input.trim()}>
          {t(locale, 'advisor.send')}
        </button>
        {micSupported && !voiceUnavailable && (
          <button
            type="button"
            aria-label={recording ? t(locale, 'advisor.mic_stop') : t(locale, 'advisor.mic_start')}
            aria-pressed={recording}
            onClick={() => void toggleRecording()}
            disabled={busy}
          >
            {recording ? t(locale, 'advisor.mic_stop') : t(locale, 'advisor.mic_start')}
          </button>
        )}
      </div>
    </main>
  )
}
