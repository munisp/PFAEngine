import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { Article, Disclosure } from '../api';
import { Badge, Empty, ErrMsg, Loading, Notice, Td, Th, humanApiErr, plainLabel } from '../ui';

// Content & disclosures — news CMS (draft → publish → archive) and the WORM
// regulatory disclosures ledger (audited RSAs, company accounts, returns).
export default function Content({ api }: { api: Api }) {
  const [tab, setTab] = useState<'news' | 'disclosures'>('news');
  return (
    <section>
      <h2>Content &amp; disclosures</h2>
      <nav className="toolbar" aria-label="Content tabs">
        <button onClick={() => setTab('news')} className={tab === 'news' ? 'primary' : undefined}>News</button>
        <button onClick={() => setTab('disclosures')} className={tab === 'disclosures' ? 'primary' : undefined}>Disclosures</button>
      </nav>
      {tab === 'news' ? <NewsCMS api={api} /> : <Disclosures api={api} />}
    </section>
  );
}

const CATEGORIES = ['PENCOM_NOTICE', 'INDUSTRY', 'PRODUCT', 'EDUCATION'];
const KINDS = ['AUDITED_RSA_FUND', 'AUDITED_COMPANY', 'ANNUAL_REPORT', 'QUARTERLY_RETURNS'];

function NewsCMS({ api }: { api: Api }) {
  const [drafts, setDrafts] = useState<Article[]>([]);
  const [feed, setFeed] = useState<Article[]>([]);
  const [form, setForm] = useState({ title: '', body: '', category: 'EDUCATION', pinned: false });
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState('');

  const refresh = useCallback(async () => {
    try {
      const [d, f] = await Promise.all([api.newsDrafts(), api.newsFeed()]);
      setDrafts(d.articles); setFeed(f.articles); setErr('');
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void refresh(); }, [refresh]);

  // One mutation at a time — publish/archive double-clicks are impossible.
  const act = async (key: string, fn: () => Promise<any>) => {
    setBusy(key);
    try { await fn(); setErr(''); await refresh(); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  return (
    <>
      <h3>Create article</h3>
      <div className="toolbar">
        <input placeholder="Title" value={form.title} onChange={e => setForm({ ...form, title: e.target.value })} style={{ width: 280 }} />
        <select value={form.category} onChange={e => setForm({ ...form, category: e.target.value })} aria-label="Category">
          {CATEGORIES.map(c => <option key={c} value={c}>{plainLabel(c)}</option>)}
        </select>
        <label><input type="checkbox" checked={form.pinned} onChange={e => setForm({ ...form, pinned: e.target.checked })} /> Pinned</label>
      </div>
      <textarea
        placeholder="Body"
        value={form.body}
        onChange={e => setForm({ ...form, body: e.target.value })}
        style={{ minHeight: 80, marginBottom: 6 }}
      />
      <button
        className="primary"
        disabled={busy !== '' || !form.title || !form.body}
        onClick={() => void act('create', () => api.newsCreate(form.title, form.body, form.category, form.pinned))
          .then(() => setForm({ title: '', body: '', category: 'EDUCATION', pinned: false }))}
      >
        {busy === 'create' ? 'Creating…' : 'Create draft'}
      </button>
      <ErrMsg msg={err} />
      {loading && <Loading label="Loading articles…" />}

      {!loading && (
        <>
          <h3>Drafts</h3>
          <table className="table">
            <thead><tr><Th>Title</Th><Th>Category</Th><Th>Pinned</Th><Th>Created</Th><Th>{''}</Th></tr></thead>
            <tbody>
              {drafts.map(a => (
                <tr key={a.id}>
                  <Td>{a.title}</Td><Td>{plainLabel(a.category)}</Td><Td>{a.pinned ? '📌' : ''}</Td>
                  <Td>{new Date(a.created_at).toLocaleDateString()}</Td>
                  <Td>
                    <button className="primary" disabled={busy !== ''} onClick={() => void act(`pub-${a.id}`, () => api.newsPublish(a.id))}>
                      {busy === `pub-${a.id}` ? 'Publishing…' : 'Publish'}
                    </button>
                  </Td>
                </tr>
              ))}
            </tbody>
          </table>
          {drafts.length === 0 && <Empty title="No drafts." />}

          <h3>Published feed</h3>
          <table className="table">
            <thead><tr><Th>Title</Th><Th>Category</Th><Th>Pinned</Th><Th>Published</Th><Th>{''}</Th></tr></thead>
            <tbody>
              {feed.map(a => (
                <tr key={a.id}>
                  <Td>{a.title}</Td><Td>{plainLabel(a.category)}</Td><Td>{a.pinned ? '📌' : ''}</Td>
                  <Td>{a.published_at ? new Date(a.published_at).toLocaleDateString() : '—'}</Td>
                  <Td>
                    <button disabled={busy !== ''} onClick={() => void act(`arch-${a.id}`, () => api.newsArchive(a.id))}>
                      {busy === `arch-${a.id}` ? 'Archiving…' : 'Archive'}
                    </button>
                  </Td>
                </tr>
              ))}
            </tbody>
          </table>
          {feed.length === 0 && <Empty title="No published articles." />}
        </>
      )}
    </>
  );
}

function Disclosures({ api }: { api: Api }) {
  const [list, setList] = useState<Disclosure[]>([]);
  const [form, setForm] = useState({ kind: 'AUDITED_RSA_FUND', title: '', period: '', ref: '', sha256: '' });
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);

  const refresh = useCallback(async () => {
    try { setList((await api.disclosuresList()).disclosures); setErr(''); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void refresh(); }, [refresh]);

  const publish = async () => {
    setBusy(true);
    try {
      await api.disclosurePublish(form.kind, form.title, form.period, form.ref, form.sha256);
      setForm({ kind: 'AUDITED_RSA_FUND', title: '', period: '', ref: '', sha256: '' });
      setErr('');
      await refresh();
    } catch (e) {
      // 409 duplicate kind+period — surface the server's message verbatim.
      setErr(humanApiErr(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <Notice tone="warn">
        Disclosures are write-once (WORM): once published, a disclosure for this period cannot be replaced.
      </Notice>
      <div className="toolbar">
        <select value={form.kind} onChange={e => setForm({ ...form, kind: e.target.value })} aria-label="Disclosure kind">
          {KINDS.map(k => <option key={k} value={k}>{plainLabel(k)}</option>)}
        </select>
        <input placeholder="Title" value={form.title} onChange={e => setForm({ ...form, title: e.target.value })} style={{ width: 220 }} />
        <input placeholder='Period (e.g. "2025" or "2025-Q3")' value={form.period} onChange={e => setForm({ ...form, period: e.target.value })} style={{ width: 180 }} />
        <input placeholder="Reference URL" value={form.ref} onChange={e => setForm({ ...form, ref: e.target.value })} style={{ width: 240 }} />
        <input placeholder="SHA-256" value={form.sha256} onChange={e => setForm({ ...form, sha256: e.target.value })} style={{ width: 260 }} />
        <button className="primary" disabled={busy || !form.title || !form.period || !form.ref || !form.sha256} onClick={() => void publish()}>
          {busy ? 'Publishing…' : 'Publish'}
        </button>
      </div>
      <ErrMsg msg={err} />
      {loading && <Loading label="Loading disclosures…" />}
      {!loading && (
        <>
          <table className="table">
            <thead><tr><Th>Kind</Th><Th>Title</Th><Th>Period</Th><Th>Ref</Th><Th>SHA-256</Th><Th>Published</Th></tr></thead>
            <tbody>
              {list.map((d, i) => (
                <tr key={`${d.kind}-${d.period}-${i}`}>
                  <Td><Badge label={d.kind} tone="info" /></Td><Td>{d.title}</Td><Td>{d.period}</Td>
                  <Td><a href={d.ref} target="_blank" rel="noreferrer">link</a></Td>
                  <Td><span className="mono" style={{ fontSize: 11 }}>{d.sha256.slice(0, 16)}…</span></Td>
                  <Td>{d.published_at ? new Date(d.published_at).toLocaleDateString() : '—'}</Td>
                </tr>
              ))}
            </tbody>
          </table>
          {list.length === 0 && <Empty title="No disclosures published." />}
        </>
      )}
    </>
  );
}
