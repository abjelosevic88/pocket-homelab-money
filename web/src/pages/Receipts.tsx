import { useEffect, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { api, V1 } from '../lib/api'
import { useApp } from '../lib/app-context'
import { ago, decimalsOf, fmtDate, fmtMoney } from '../lib/format'
import { PHONE_CHECKED } from '../lib/receipts'
import type { GuessRun, Merchant, Receipt, ReceiptProvider, ReceiptScan, ReceiptSettings, ScanStatus, ShopRule } from '../lib/types'
import { Card, CopyField, Empty, Field, Loading, MenuButton, Modal, PageHeader, Segmented, SettingRow, Spinner, Switch, Tabs, clickRow, errMsg, useAsync, useDebounce, useToast } from '../components/ui'
import { AccountSelect, CategorySelect } from '../components/pickers'
import { Select } from '../components/Select'
import { ReceiptCard } from '../components/ReceiptCard'
import { ReceiptScanner } from '../components/ReceiptScanner'
import { Icon } from '../components/icons'
import { KeyBanner, KeyNote } from '../components/AIKey'

type Tab = 'receipts' | 'log' | 'shops' | 'setup'

export default function Receipts() {
  const [sp, setSp] = useSearchParams()
  const tab = (sp.get('tab') as Tab) || 'receipts'
  const [scanning, setScanning] = useState(false)
  const [rev, setRev] = useState(0)
  return (
    <>
      <PageHeader title="Receipts" sub="Fiscal receipts read from their QR code: the shop, every item, booked as one transaction."
        actions={<button type="button" className="btn primary" onClick={() => setScanning(true)}><Icon name="camera" size={16} />Scan a receipt</button>} />
      <Tabs<Tab> value={tab} onChange={t => setSp(t === 'receipts' ? {} : { tab: t }, { replace: true })}
        tabs={[{ id: 'receipts', label: 'Receipts', icon: 'receipt' }, { id: 'log', label: 'Scan log', icon: 'history' }, { id: 'shops', label: 'Shops', icon: 'bank' }, { id: 'setup', label: 'Settings & iPhone', icon: 'settings' }]} />
      <div style={{ marginTop: 14 }} key={rev}>
        {tab === 'receipts' && <ReceiptList />}
        {tab === 'log' && <ScanLog />}
        {tab === 'shops' && <Shops />}
        {tab === 'setup' && <Setup />}
      </div>
      {scanning && <ReceiptScanner onClose={() => { setScanning(false); setRev(r => r + 1) }} />}
    </>
  )
}

function ReceiptList() {
  const { currencies } = useApp()
  const [q, setQ] = useState('')
  const dq = useDebounce(q, 250)
  const [open, setOpen] = useState<number | null>(null)
  const { data, reload } = useAsync(() => api.get<{ items: Receipt[]; total: number }>(`${V1}/receipts?limit=200&q=${encodeURIComponent(dq)}`), [dq])
  return (
    <>
      <Waiting onBooked={reload} />
      <div className="toolbar">
        <div className="search"><Icon name="search" size={15} /><input value={q} onChange={e => setQ(e.target.value)} placeholder="Search shop, item (mlijeko, kafa…) or receipt number" /></div>
      </div>
      {!data ? <Loading /> : data.items.length === 0 ? <Empty title={q ? 'No receipt matches' : 'No receipts yet'}>{q ? 'Try another word.' : 'Scan the QR code at the bottom of a fiscal receipt: the shop and every item come with it.'}</Empty> : (
        <div className="list-card">
          {data.items.map(r => {
            const dec = decimalsOf(r.currency, currencies)
            return (
              <div key={r.id} className="tx-row" {...clickRow(() => setOpen(r.id))}>
                <span className="pick"><span className="cat-ico">🧾</span></span>
                <span className="tx-main">
                  <span className="t">{r.merchant?.display_name || (!r.complete && r.shop_name) || 'Unknown shop'}{!r.complete && (r.still_trying ? <span title="Shop and items still to come">⏳</span> : <span title={r.shop_name ? 'Named by you: the tax office never sent it' : 'The tax office never sent it'}>{r.shop_name ? '✍️' : '⚠️'}</span>)}{r.kind === 'refund' && <span className="badge warn">refund</span>}</span>
                  <span className="s">{[fmtDate(r.date), r.time, r.item_count ? `${r.item_count} items` : '', r.method, r.transaction_id ? '' : 'not booked'].filter(Boolean).join(' · ')}</span>
                </span>
                <b className="amt">{r.kind === 'refund' ? '+' : '−'}{fmtMoney(r.total, r.currency, dec)}</b>
              </div>
            )
          })}
          {data.total > data.items.length && <div className="muted small" style={{ padding: 10 }}>Showing {data.items.length} of {data.total}. Search to narrow down.</div>}
        </div>
      )}
      {open && <ReceiptModal id={open} onClose={() => setOpen(null)} onChanged={reload} />}
    </>
  )
}

function ReceiptModal({ id, onClose, onChanged }: { id: number; onClose: () => void; onChanged: () => void }) {
  const { toast } = useToast()
  const navigate = useNavigate()
  const { data: r, reload } = useAsync(() => api.get<Receipt>(`${V1}/receipts/${id}`), [id])
  if (!r) return null
  const del = async (withTx: boolean) => {
    if (!confirm(withTx ? 'Delete the receipt and the transaction booked from it?' : 'Delete the receipt? The transaction stays.')) return
    await api.del(`${V1}/receipts/${r.id}${withTx ? '?transaction=1' : ''}`)
    toast('Receipt deleted'); onChanged(); onClose()
  }
  const book = async () => {
    try {
      const out = await api.post<{ message: string }>(`${V1}/receipts/${r.id}/book`, {})
      toast(out.message); reload(); onChanged()
    } catch (e) { toast(errMsg(e), 'err') }
  }
  return (
    <Modal title="Receipt" onClose={onClose} footer={<>
      <MenuButton label="Delete" className="btn ghost" width={270} items={[
        { label: r.transaction_id ? 'Delete the receipt, keep the transaction' : 'Delete the receipt', icon: 'trash', onSelect: () => del(false) },
        ...(r.transaction_id ? [{ label: 'Delete the receipt and its transaction', icon: 'trash', danger: true, onSelect: () => del(true) }] : []),
      ]}><Icon name="trash" size={15} />Delete…</MenuButton>
      <span className="spacer" />
      {r.transaction_id ? <button type="button" className="btn primary" onClick={() => navigate(`/transactions/${r.transaction_id}`)}>Open the transaction</button>
        : <button type="button" className="btn primary" onClick={book}>Book it</button>}
    </>}>
      <ReceiptCard receipt={r} />
    </Modal>
  )
}

/** Receipts the tax office did not have yet when scanned: nothing booked;
 *  the server asks again through the day and books them once they are there. */
function Waiting({ onBooked }: { onBooked: () => void }) {
  const { currencies, reloadAccounts } = useApp()
  const { toast } = useToast()
  const [busy, setBusy] = useState(0)
  const { data, reload } = useAsync(() => api.get<{ items: ReceiptScan[]; total: number }>(`${V1}/receipts/scans?status=waiting,missing&limit=100`), [])
  if (!data || data.items.length === 0) return null
  const act = async (s: ReceiptScan, what: 'retry' | 'book' | 'reject') => {
    if (what === 'reject' && !confirm('Reject this receipt? Nothing gets booked and Pocket Money stops asking about it.')) return
    setBusy(s.id)
    try {
      const r = await api.post<{ status: string; message: string }>(`${V1}/receipts/scans/${s.id}/${what}`)
      toast(what === 'reject' ? 'Rejected' : r.status === 'waiting' ? 'Still not there, Pocket Money keeps asking' : r.message || r.status)
      if (r.status !== 'waiting' && r.status !== 'missing') { onBooked(); reloadAccounts().catch(() => {}); window.dispatchEvent(new CustomEvent('pm:receipts')) }
      reload()
    } catch (e) { toast(errMsg(e), 'err') } finally { setBusy(0) }
  }
  return (
    <Card title={`Waiting for the tax office · ${data.total}`} className="waiting-card">
      <p className="muted small" style={{ marginTop: 0 }}>Scanned before the shop sent them to the tax office. Nothing is booked yet: Pocket Money asks again through the day and books each one with its shop and items once it is there.</p>
      {data.items.some(s => PHONE_CHECKED.has(s.country)) && (
        <p className="muted small">🇷🇸 Serbia's tax office does not answer Pocket Money from abroad, and this page cannot reach it either. The Pocket Homelab app checks Serbian receipts from your phone when you open Money → Receipts, or tap Check now there. That works while the phone is in Serbia.</p>
      )}
      <div className="waiting-list">
        {data.items.map(s => {
          const when = s.issued_at ? new Date(s.issued_at) : null
          const hm = (d: Date) => d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
          return (
            <div key={s.id} className="tx-row waiting-row">
              <span className="pick"><span className="cat-ico">{s.status === 'missing' ? '⚠️' : '⏳'}</span></span>
              <span className="tx-main">
                <span className="t">{when ? `${fmtDate(s.issued_at!.slice(0, 10))} ${hm(when)}` : s.receipt_key}{s.status === 'missing' && <span className="badge danger">still missing</span>}</span>
                <span className="s">{s.status === 'missing' ? s.message : <>scanned {ago(s.created_at)}{PHONE_CHECKED.has(s.country) ? <> · checked from the app</> : s.next_try_at && <> · next check at {hm(new Date(s.next_try_at))}</>}</>}</span>
              </span>
              {s.total > 0 && <b className="amt">−{fmtMoney(s.total, s.currency, decimalsOf(s.currency, currencies))}</b>}
              <span className="row waiting-actions" style={{ gap: 6 }}>
                {!PHONE_CHECKED.has(s.country) && <button type="button" className="btn sm" disabled={busy === s.id} onClick={() => act(s, 'retry')} title="Ask the tax office now">{busy === s.id ? <Spinner /> : <Icon name="refresh" size={14} />}Check now</button>}
                <button type="button" className="btn sm" disabled={busy === s.id} onClick={() => act(s, 'book')} title="Book the total and time from the QR code now; shop and items follow if the tax office ever has it">Book from QR</button>
                <button type="button" className="btn sm danger-ghost" disabled={busy === s.id} onClick={() => act(s, 'reject')} title="Stop waiting, book nothing"><Icon name="x" size={14} />Reject</button>
              </span>
            </div>
          )
        })}
      </div>
    </Card>
  )
}

const SCAN_BADGE: Record<ScanStatus, [string, string]> = {
  waiting: ['warn', 'not at tax office yet'], missing: ['danger', 'still missing'], rejected: ['', 'rejected'],
  done: ['ok', 'booked'], partial: ['warn', 'waiting'], pending: ['warn', 'pending'], duplicate: ['', 'duplicate'], invalid: ['danger', 'invalid'],
  skipped: ['', 'skipped'], unsupported: ['danger', 'not a receipt'], failed: ['danger', 'failed'],
}

function ScanLog() {
  const { currencies } = useApp()
  const { toast } = useToast()
  const [status, setStatus] = useState('')
  const { data, reload } = useAsync(() => api.get<{ items: ReceiptScan[]; total: number }>(`${V1}/receipts/scans?limit=300&status=${status}`), [status])
  const retry = async (s: ReceiptScan) => {
    try {
      const r = await api.post<{ status: string; message: string }>(`${V1}/receipts/scans/${s.id}/retry`)
      toast(r.message || r.status); reload()
    } catch (e) { toast(errMsg(e), 'err') }
  }
  return (
    <>
      <div className="filters">
        {[['', 'All'], ['done', 'Booked'], ['waiting,missing', 'Not at tax office'], ['partial', 'Waiting'], ['duplicate', 'Duplicates'], ['failed', 'Failed'], ['unsupported', 'Not receipts']].map(([v, l]) => (
          <button key={v} type="button" className={`chip ${status === v ? 'active' : ''}`} onClick={() => setStatus(v)}>{l}</button>
        ))}
        {data && <span className="muted small">{data.total.toLocaleString()} scans</span>}
      </div>
      {!data ? <Loading /> : data.items.length === 0 ? <Empty title="Nothing scanned yet">Every scan lands here first — with the tax office's raw answer — whatever became of it.</Empty> : (
        <Card flush>
          <table className="table compact">
            <thead><tr><th>When</th><th>Status</th><th>Receipt</th><th>Via</th><th>Details</th><th /></tr></thead>
            <tbody>
              {data.items.map(s => {
                const [cls, label] = SCAN_BADGE[s.status] || ['', s.status]
                return (
                  <tr key={s.id}>
                    <td className="nowrap" title={s.created_at}>{ago(s.created_at)}</td>
                    <td><span className={`badge ${cls}`}>{label}</span>{s.attempts > 1 && <span className="muted small"> ×{s.attempts}</span>}</td>
                    <td>{s.receipt_id ? <>{s.merchant_name || s.receipt_key}{s.total > 0 && <span className="muted"> · {fmtMoney(s.total, s.currency, decimalsOf(s.currency, currencies))}</span>}</> : <span className="muted ellipsis" style={{ maxWidth: 260, display: 'inline-block' }}>{s.receipt_key || s.url}</span>}<div className="muted small">{s.country}</div></td>
                    <td className="muted small">{s.source}</td>
                    <td className="small" style={{ maxWidth: 340 }}>{s.message}{s.next_try_at && <div className="muted">next try {ago(s.next_try_at)}</div>}</td>
                    <td className="nowrap" style={{ textAlign: 'right' }}>
                      {s.transaction_id && <Link className="btn ghost xs" to={`/transactions/${s.transaction_id}`} title="Open the transaction"><Icon name="arrow-right" size={13} /></Link>}
                      {s.has_raw && <a className="btn ghost xs" href={`${V1}/receipts/scans/${s.id}/raw`} target="_blank" rel="noreferrer" title="The tax office's raw answer"><Icon name="code" size={13} /></a>}
                      {s.provider && ['partial', 'pending', 'failed', 'invalid'].includes(s.status) && <button type="button" className="btn ghost xs" onClick={() => retry(s)} title="Ask the tax office again"><Icon name="refresh" size={13} /></button>}
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </Card>
      )}
    </>
  )
}

function Shops() {
  const { currencies } = useApp()
  const { data, reload } = useAsync(() => api.get<Merchant[]>(`${V1}/merchants`), [])
  const [edit, setEdit] = useState<Merchant | null>(null)
  if (!data) return <Loading />
  if (data.length === 0) return <Empty title="No shops yet">Shops appear with their first scanned receipt. Give each one a short name, a category and an account here.</Empty>
  return (
    <>
      <Card flush>
        <table className="table compact">
          <thead><tr><th>Shop</th><th>Category</th><th>Receipts</th><th style={{ textAlign: 'right' }}>Spent</th><th>Last</th></tr></thead>
          <tbody>
            {data.map(m => (
              <tr key={m.id} {...clickRow(() => setEdit(m))} style={{ cursor: 'pointer' }}>
                <td><b>{m.display_name}</b><div className="muted small">{m.name} · {m.tax_id}{m.city ? ` · ${m.city}` : ''}</div></td>
                <td>{m.category_name ? `${m.category_icon || '•'} ${m.category_name}` : <span className="muted">learned</span>}</td>
                <td><Link to={`/products?merchant=${m.id}`} onClick={e => e.stopPropagation()}>{m.receipts}</Link></td>
                <td style={{ textAlign: 'right' }}>{fmtMoney(m.spent, m.currency, decimalsOf(m.currency, currencies))}</td>
                <td className="muted">{m.last_date ? fmtDate(m.last_date) : ''}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </Card>
      {edit && <ShopForm m={edit} onClose={() => setEdit(null)} onSaved={() => { setEdit(null); reload() }} />}
    </>
  )
}

function ShopForm({ m, onClose, onSaved }: { m: Merchant; onClose: () => void; onSaved: () => void }) {
  const { toast } = useToast()
  const [name, setName] = useState(m.display_name)
  const [desc, setDesc] = useState(m.description)
  const [cat, setCat] = useState<number | null>(m.category_id)
  const [acct, setAcct] = useState<number | null>(m.account_id)
  const [apply, setApply] = useState(true)
  const save = async (e: React.FormEvent) => {
    e.preventDefault()
    try {
      const r = await api.put<{ updated: number }>(`${V1}/merchants/${m.id}`, { display_name: name, description: desc, ...(cat !== m.category_id ? { category_id: cat || 0 } : {}), account_id: acct || 0, apply })
      toast(r.updated ? `Saved · ${r.updated} transactions updated` : 'Saved')
      onSaved()
    } catch (err) { toast(errMsg(err), 'err') }
  }
  return (
    <Modal title={m.display_name} onClose={onClose} size="sm">
      <form onSubmit={save} className="form">
        <Field label="Name on transactions" help={`The tax office calls it “${m.name}”.`}><input value={name} onChange={e => setName(e.target.value)} autoFocus /></Field>
        <Field label="Description on transactions" help="Empty: automatic (your usual words for the category). Changing the description of one of its bookings sets it too."><input value={desc} onChange={e => setDesc(e.target.value)} placeholder="Automatic" /></Field>
        <Field label="Category" help={m.category_source === 'rule' ? 'Set from the shop’s name. Pick one to make it yours.' : m.category_source === 'you' ? 'Your choice: new receipts from this shop get it.' : 'Empty: from the items on each receipt.'} group><CategorySelect value={cat} onChange={setCat} placeholder="Learned" clearLabel="Learned" /></Field>
        <Field label="Account" help="Always book this shop here (else by payment method)." group><AccountSelect value={acct} onChange={id => setAcct(id || null)} placeholder="By payment method" clearLabel="By payment method" /></Field>
        <SettingRow title="Also update what is already booked" help="Renames and re-categorises the transactions booked from this shop's receipts (ones you renamed by hand stay)."><Switch checked={apply} onChange={setApply} /></SettingRow>
        <div className="form-actions"><span className="spacer" /><button type="button" className="btn" onClick={onClose}>Cancel</button><button className="btn primary">Save</button></div>
      </form>
    </Modal>
  )
}

/** Items the AI writes for expenses typed by hand ("pica i krofna" → Pica, Krofna). */
function GuessItems({ st, save }: { st: ReceiptSettings; save: (p: Partial<ReceiptSettings>) => void }) {
  const { toast } = useToast()
  const [busy, setBusy] = useState(false)
  const [last, setLast] = useState(st.guess_last)
  const [pending, setPending] = useState(st.guess_pending)
  const [running, setRunning] = useState(st.guess_running)
  const [follow, setFollow] = useState(!!st.guess_running)
  // while a run is under way: its progress every 2 s, then the result
  useEffect(() => {
    if (!follow) return
    let stop = false
    const tick = async () => {
      try {
        const r = await api.get<{ running: GuessRun | null; last: GuessRun | null; pending: number }>(`${V1}/receipts/guess-items`)
        if (stop) return
        setRunning(r.running); setLast(r.last); setPending(r.pending)
        if (!r.running) {
          setFollow(false)
          if (r.last) toast(r.last.error ? `Guessing stopped: ${r.last.error}` : `Done: ${r.last.itemized} of ${r.last.checked} expenses got items`, r.last.error ? 'err' : undefined)
        }
      } catch { /* next tick */ }
    }
    const id = setInterval(tick, 2000)
    void tick()
    return () => { stop = true; clearInterval(id) }
  }, [follow, toast])
  const runNow = async () => {
    setBusy(true)
    try {
      const r = await api.post<{ started: boolean; expenses: number }>(`${V1}/receipts/guess-items`, { days: 30 })
      if (r.started) setFollow(true)
      else toast('Nothing left to guess')
    } catch (e) { toast(errMsg(e), 'err') } finally { setBusy(false) }
  }
  return (
    <Card title="Items for what I type" sub="An expense without a receipt that names what you bought (“pica i krofna”, 8 KM) gets receipt lines like a scanned one (Pica 6.00, Krofna 2.00), so products and their statistics include it. A fill-up from Pocket Garage gets its fuel by the litre. Every other expense gets one line named for what it paid for: a bill (“Racun za telefon”) is Telefon, a vague word (“Nabavka za kuci”) is Namirnice.">
      <SettingRow title="Guess items when I save an expense" help={<>A few seconds after it is saved (web, quick add, templates, the phone app, or another Pocket app such as Garage), the AI reads the description and splits the amount by what such things usually cost, using your products' last prices. Editing the amount or description guesses again; a scanned receipt for the same purchase replaces the guess. {st.ai_ready ? <b>{st.ai_detail}.</b> : <span className="bad">{st.ai_detail}</span>}</>}>
        <Switch checked={st.guess_items && st.ai_ready} disabled={!st.ai_ready} onChange={v => save({ guess_items: v })} />
      </SettingRow>
      <KeyNote info={st.ai_key} feature="item guesses" on={st.guess_items && st.ai_ready} />
      <KeyBanner info={st.ai_key} feature="item guesses" className="mt-sm" />
      {st.guess_items && st.ai_ready && (running ? <GuessProgress run={running} /> : (
        <SettingRow title={pending > 0 ? `${pending} typed expenses of the last 30 days not looked at` : 'Every typed expense of the last 30 days has been looked at'}
          help={last ? `Last run: ${last.checked} looked at · ${last.itemized} got items · ${last.none} without${last.failed ? ` · ${last.failed} failed` : ''}.` : 'Expenses saved before this was on are guessed here.'}>
          {pending > 0 && <button type="button" className="btn sm" disabled={busy || follow} onClick={runNow}><Icon name="sparkles" size={14} />{busy || follow ? 'Starting…' : 'Guess them now'}</button>}
        </SettingRow>
      ))}
    </Card>
  )
}

const guessTriggers: Record<string, string> = { manual: 'Guess them now', retry: 'hourly retry', entry: 'a saved expense' }

/** The guessing run under way: how far it got and what came of it so far. */
function GuessProgress({ run }: { run: GuessRun }) {
  const total = Math.max(run.checked, 1)
  const asking = run.next > run.done ? `asking the AI about ${run.done + 1}–${run.next}` : 'waiting for its turn'
  return (
    <SettingRow title={<><Spinner /> Guessing items: {run.done} of {run.checked} done</>}
      help={<>
        <div className="bar mt-sm" style={{ maxWidth: 420 }}><span className="fill" style={{ width: `${Math.round(run.done / total * 100)}%` }} /></div>
        {`Started by ${guessTriggers[run.trigger] || run.trigger} ${ago(run.start)}, ${asking} · ${run.itemized} got items · ${run.none} without${run.failed ? ` · ${run.failed} failed` : ''}.`}
      </>}>
      <span />
    </SettingRow>
  )
}

function Setup() {
  const { settings } = useApp()
  const { toast } = useToast()
  const [st, setSt] = useState<ReceiptSettings | null>(null)
  const { data: providers } = useAsync(() => api.get<ReceiptProvider[]>(`${V1}/receipts/providers`), [])
  useEffect(() => { api.get<ReceiptSettings>(`${V1}/receipts/settings`).then(setSt) }, [])
  const save = async (patch: Partial<ReceiptSettings> & { reset_shop_rules?: boolean }) => {
    setSt(x => x && { ...x, ...patch })
    const body: Record<string, unknown> = { ...patch }
    if ('card_account_id' in patch) body.card_account_id = patch.card_account_id || 0
    if ('cash_account_id' in patch) body.cash_account_id = patch.cash_account_id || 0
    try { setSt(await api.put<ReceiptSettings>(`${V1}/receipts/settings`, body)); toast('Saved') } catch (e) { toast(errMsg(e), 'err') }
  }
  const [sorting, setSorting] = useState(false)
  const sortNow = async (redo = false) => {
    if (redo && !confirm('Forget what the AI said about your products and ask again? Categories you chose yourself stay.')) return
    setSorting(true)
    try {
      const r = await api.post<{ asked: number; sorted: number }>(`${V1}/products/sort${redo ? '?redo=1' : ''}`)
      toast(`${r.sorted} of ${r.asked} products sorted`)
      setSt(await api.get<ReceiptSettings>(`${V1}/receipts/settings`))
    } catch (e) { toast(errMsg(e), 'err') } finally { setSorting(false) }
  }
  const base = settings?.base_url || window.location.origin
  if (!st) return <Loading />
  return (
    <div className="stack" style={{ display: 'grid', gap: 16 }}>
      <Card title="Booking">
        <SettingRow title="Card payments go to" help="Receipts paid by card (or anything but cash)."><div style={{ width: 240 }}><AccountSelect value={st.card_account_id} onChange={id => save({ card_account_id: id || null })} placeholder="Default account" clearLabel="Default account" /></div></SettingRow>
        <SettingRow title="Cash payments go to" help="Empty: your first cash account."><div style={{ width: 240 }}><AccountSelect value={st.cash_account_id} onChange={id => save({ cash_account_id: id || null })} placeholder="First cash account" clearLabel="First cash account" /></div></SettingRow>
        <SettingRow title="Link to what I typed" help="A receipt with the same amount within a day of a transaction you entered by hand is linked to it instead of booked twice."><Switch checked={st.attach_manual} onChange={v => save({ attach_manual: v })} /></SettingRow>
        <SettingRow title="Split by item category" help="Book a receipt in parts, one per category of its items' product groups (milk → Groceries, shampoo → Cosmetics). Off: one category, split later with one click."><Switch checked={st.split_items} onChange={v => save({ split_items: v })} /></SettingRow>
      </Card>
      <Card title="Filling in automatically" sub="How a scanned receipt gets its category and description. Change the category or description of one booked receipt and that shop keeps it from then on.">
        <SettingRow title="Let the AI fill in every receipt" help={<>A few seconds after booking, the AI looks at the whole receipt — shop, day and time, items, your earlier visits there and the words you use at which time of day — and picks the category and description (lunch, not breakfast, at 17:52). Without an AI the rules below do it alone. {st.ai_ready ? <b>{st.ai_detail}.</b> : <span className="bad">{st.ai_detail}</span>}</>}>
          <Switch checked={st.ai_review && st.ai_ready} disabled={!st.ai_ready} onChange={v => save({ ai_review: v })} />
        </SettingRow>
        <KeyNote info={st.ai_key} feature="receipt filling" on={st.ai_review && st.ai_ready} />
        <SettingRow title="Sort new products with AI" help={<>Each product nobody has categorised yet is sent once — its name only, with your category list and a few of your own bookings as examples — and the answer is remembered. {st.ai_ready ? <b>{st.ai_detail}.</b> : <span className="bad">{st.ai_detail}</span>}</>}>
          <Switch checked={st.ai_items} disabled={!st.ai_ready && !st.ai_items} onChange={v => save({ ai_items: v })} />
        </SettingRow>
        <KeyNote info={st.ai_key} feature="product sorting" on={st.ai_items} />
        {st.ai_items && (
          <SettingRow title={st.unsorted_products > 0 ? `${st.unsorted_products} products not asked about yet` : 'Every product has been sorted'} help="Products from receipts scanned before the AI was on are sorted here. Asking again redoes the AI's answers (after you changed your categories, say); your own choices stay.">
            <div className="row" style={{ gap: 6 }}>
              {st.unsorted_products > 0 && <button type="button" className="btn sm" disabled={sorting} onClick={() => sortNow()}><Icon name="sparkles" size={14} />{sorting ? 'Sorting…' : 'Sort them now'}</button>}
              <button type="button" className="btn ghost sm" disabled={sorting} onClick={() => sortNow(true)}>Ask again</button>
            </div>
          </SettingRow>
        )}
        <SettingRow title="Describe it the way I do" help="The description is the one you use most for that category (“Nabavka za kuci” for groceries), not the shop's name."><Switch checked={st.own_words} onChange={v => save({ own_words: v })} /></SettingRow>
        <SettingRow title="Put shops on the map" help="Looks the shop's address up once on OpenStreetMap and pins the transaction there (for Pocket Day and Movement)."><Switch checked={st.geocode} onChange={v => save({ geocode: v })} /></SettingRow>
        <ShopRules rules={st.shop_rules} isDefault={st.shop_rules_default} onSave={rules => save({ shop_rules: rules })} onReset={() => save({ reset_shop_rules: true })} />
      </Card>
      <GuessItems st={st} save={save} />
      <Card title="Daily product check" sub="Every day, products without a group are placed: by the groups' keywords, next to similar products you already grouped (“Jabuka zlatni” joins “Jabuka BIO”), and — if you choose — by AI, which also makes new groups for what fits none.">
        <SettingRow title="Check" help={st.group_job === 'ai' && !st.ai_ready ? <span className="bad">{st.ai_detail}</span> : st.group_job === 'ai' ? `Names of products it cannot place otherwise are sent once. ${st.ai_detail}.` : 'No AI: keywords and similar products only.'}>
          <Segmented size="sm" value={st.group_job} onChange={v => save({ group_job: v })} options={[{ value: 'off', label: 'Off' }, { value: 'keywords', label: 'Keywords' }, { value: 'ai', label: '+ AI', disabled: !st.ai_ready && st.group_job !== 'ai' }]} />
        </SettingRow>
        {st.group_job === 'ai' && <KeyNote info={st.ai_key} feature="product grouping" on />}
        {st.group_job === 'ai' && <SettingRow title="Make the groups it suggests" help="When a product fits none of your groups, the AI creates a new one (Bakery, Pet food…) and puts it there. Off: they wait in the report for you to click Create."><Switch checked={st.group_auto_create} onChange={v => save({ group_auto_create: v })} /></SettingRow>}
        <SettingRow title="Also on every scan" help={`A receipt's new products are grouped the moment it is scanned (keywords and similar products${st.group_job === 'ai' ? ', then AI' : ''}); the daily check catches what is left.`}><Switch checked={st.group_on_scan} onChange={v => save({ group_on_scan: v })} /></SettingRow>
        {st.group_job !== 'off' && <>
          <SettingRow title="At" help="Runs once a day from this hour, only when there are products without a group.">
            <div style={{ width: 110 }}><Select value={String(st.group_job_hour)} onChange={v => save({ group_job_hour: Number(v) })} options={Array.from({ length: 24 }, (_, h) => ({ value: String(h), label: `${String(h).padStart(2, '0')}:00` }))} ariaLabel="Hour" /></div>
          </SettingRow>
          <SettingRow title="Send me the report" help="Through your notification settings, only when something was grouped or a new group is suggested."><Switch checked={st.group_job_notify} onChange={v => save({ group_job_notify: v })} /></SettingRow>
        </>}
        <SettingRow title="Reports" help="What each run did, the groups it suggests, and what is still without a group.">
          <Link className="btn sm" to="/products?report=1"><Icon name="history" size={14} />Open the reports</Link>
        </SettingRow>
      </Card>
      <Card title="iPhone: scan from the Shortcuts app" sub="Faster than opening Pocket Money: scan, and a notification says what was booked.">
        <ol className="steps small">
          <li>Create a token in <Link to="/settings/tokens">Settings → API &amp; apps</Link> (name it “iPhone receipts”).</li>
          <li>In <b>Shortcuts</b>, new shortcut: <b>Scan QR or Barcode</b>.</li>
          <li>Add <b>Get Contents of URL</b> with this address, Method <b>POST</b>, header <code>Authorization</code> = <code>Bearer &lt;your token&gt;</code>, Request Body <b>Form</b> with <code>url</code> = <i>QR/Barcode</i> and <code>source</code> = <code>shortcut</code>:
            <CopyField value={`${base}/api/v1/receipts/scan?format=text`} /></li>
          <li>Add <b>Show Notification</b> with <i>Contents of URL</i>. Name it “Scan receipt” and add it to the Home Screen, or say “Hey Siri, scan receipt”.</li>
          <li>Optional: turn on <b>Show in Share Sheet</b> for URLs, so a receipt opened in Safari can be shared to it.</li>
        </ol>
        <p className="muted small">Pocket Money is only reachable on your tailnet, so the phone needs Tailscale on.</p>
      </Card>
      <Card title="Countries" sub="Each country's fiscal receipts are read by their own plug-in; more can be added.">
        <table className="table compact">
          <thead><tr><th>Country</th><th>Currency</th><th>Items</th><th /></tr></thead>
          <tbody>
            {(providers || []).map(p => (
              <tr key={p.id}><td><b>{p.name}</b><div className="muted small">{p.country}</div></td><td>{p.currency}</td><td>{p.items ? '✓' : '—'}</td><td className="muted small">{p.note}</td></tr>
            ))}
          </tbody>
        </table>
      </Card>
    </div>
  )
}

/** "Shops with one of these words in their registered name go to this category." */
function ShopRules({ rules, isDefault, onSave, onReset }: { rules: ShopRule[]; isDefault: boolean; onSave: (r: ShopRule[]) => void; onReset: () => void }) {
  const [list, setList] = useState(rules)
  useEffect(() => setList(rules), [rules])
  const dirty = JSON.stringify(list) !== JSON.stringify(rules)
  const set = (i: number, patch: Partial<ShopRule>) => setList(l => l.map((r, j) => j === i ? { ...r, ...patch } : r))
  return (
    <div className="shop-rules">
      <div className="row"><b className="small">Shop names</b><span className="muted small">&nbsp;· shops with one of these words in their registered name get the category{isDefault ? ' (suggested rules, matched to your categories)' : ''}</span></div>
      {list.map((r, i) => (
        <div key={i} className="shop-rule">
          <input value={r.keywords} onChange={e => set(i, { keywords: e.target.value })} placeholder="apoteka, ljekarna" />
          <div style={{ width: 200 }}><CategorySelect value={r.category_id || null} onChange={id => set(i, { category_id: id || 0 })} kind="expense" /></div>
          <button type="button" className="btn ghost icon-only xs" aria-label="Remove" onClick={() => setList(l => l.filter((_, j) => j !== i))}><Icon name="x" size={14} /></button>
        </div>
      ))}
      <div className="row" style={{ gap: 6 }}>
        <button type="button" className="btn ghost sm" onClick={() => setList(l => [...l, { keywords: '', category_id: 0 }])}><Icon name="plus" size={14} />Rule</button>
        {!isDefault && <button type="button" className="btn ghost sm" onClick={onReset}>Back to the suggested rules</button>}
        <span className="spacer" />
        {dirty && <button type="button" className="btn primary sm" onClick={() => onSave(list)}>Save rules</button>}
      </div>
    </div>
  )
}
