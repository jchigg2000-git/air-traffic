import { useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api, qk, type GatewayRequest } from '../lib/api.ts'
import PageHeader from '../components/PageHeader.tsx'
import ApiStateBanner from '../components/ApiStateBanner.tsx'
import { relativeTime, fmtNum } from '../lib/format.ts'
import { useClock } from '../lib/useClock.ts'

const COLS = 'grid-cols-[0.6fr_0.7fr_0.7fr_0.9fr_0.9fr_2.2fr_0.7fr_0.5fr_0.7fr]'

// Action colours track what the gateway actually did to the request, not how
// worried to be: mask and block both mean the filter fired.
const ACTION_COLOR: Record<string, string> = {
  pass: 'var(--faint)',
  detect: 'var(--accent)',
  mask: 'var(--amber)',
  block: 'var(--red)',
  error: 'var(--red)',
}

function ActionChip({ action, title, color: tone }: { action: string; title?: string; color?: string }) {
  const color = tone ?? ACTION_COLOR[action] ?? 'var(--muted)'
  return (
    <span
      className="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[10px] font-medium uppercase tracking-wide"
      style={{ borderColor: 'var(--line)', color }}
      title={title}
    >
      <span className="inline-block h-1.5 w-1.5 rounded-full" style={{ background: color }} />
      {action}
    </span>
  )
}

// "SSN×2, EMAIL×1" — counts and types only, mirroring what the gateway logs.
// A value never leaves the data plane, so there is nothing here to reveal.
function summarize(reds: GatewayRequest['redactions']): string {
  const counts = new Map<string, number>()
  for (const red of reds ?? []) counts.set(red.type, (counts.get(red.type) ?? 0) + 1)
  return [...counts.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([t, n]) => `${t}×${n}`)
    .join(', ')
}

function redactionSummary(r: GatewayRequest): string {
  return summarize(r.redactions)
}

// The reply's half of the row, from a gateway running the response guard.
// Kept apart from the request's: one is what the caller sent, the other what
// the vendor sent back, and the two have different remedies.
function responseSummary(r: GatewayRequest): string {
  return summarize(r.response_redactions)
}

function responseTitle(r: GatewayRequest): string {
  if (r.response_guard === 'unguardable')
    return r.error
      ? 'The response guard could not read the vendor reply, so the gateway refused it (fail-closed).'
      : 'The response guard could not scan all of the vendor reply as one text (unreadable, too large to hold, or cut at its hold limit); it was relayed flagged.'
  if (!r.response_action) return 'Reply scanned by the response guard — nothing found.'
  const what = responseSummary(r)
  if (r.response_action === 'block')
    return `Reply refused by the response guard: ${what}. ${r.stream ? 'The stream was cut before the value was sent.' : 'The caller received an error instead.'}`
  if (r.response_action === 'mask') return `Masked in the vendor's reply before it reached the caller: ${what}.`
  return `Found in the vendor's reply and relayed as-is (monitor only): ${what}.`
}

// Which app sent the request, and — when the app carries its own baseline —
// which posture it was served under. Requests authenticated by the legacy
// GATEWAY_CLIENT_KEYS env var report "env"; anything older than the keystore
// carries no attribution at all.
function appLabel(r: GatewayRequest): string {
  return r.app_id || '—'
}

function attributionTitle(r: GatewayRequest): string {
  const parts = [`key ${r.key_id || 'unknown'}`]
  if (r.subject) parts.push(`subject ${r.subject}`)
  if (r.baseline) parts.push(`baseline ${r.baseline}`)
  if (r.requested_baseline)
    parts.push(`app's baseline ${r.requested_baseline} not pulled by the gateway; served under ${r.baseline || 'the global action'}`)
  return parts.join(' · ')
}

// A request the gateway failed itself (no upstream, upstream unreachable, bad
// body…) shows as an error whatever the pipeline had decided before it failed:
// nothing reached the vendor, so "mask" or "pass" would read as delivered.
function actionLabel(r: GatewayRequest): { action: string; title?: string } {
  if (!r.error) return { action: r.action }
  return { action: 'error', title: `${r.error} — the gateway answered; nothing was relayed (pipeline action: ${r.action})` }
}

function statusColor(status: number | undefined): string {
  if (!status) return 'var(--faint)'
  if (status >= 500) return 'var(--red)'
  if (status >= 400) return 'var(--amber)'
  return 'var(--green)'
}

export default function GatewayTraffic() {
  const now = useClock(1000)
  const [live, setLive] = useState(true)
  const [filter, setFilter] = useState('')

  const traffic = useQuery({
    queryKey: qk.gatewayRequests,
    queryFn: () => api.gatewayRequests(200),
    refetchInterval: live ? 3000 : false,
  })

  const rows = useMemo(() => {
    const all = traffic.data ?? []
    if (!filter.trim()) return all
    const q = filter.toLowerCase()
    return all.filter((r) =>
      [
        r.route,
        r.model ?? '',
        r.action,
        r.error ?? '',
        r.request_id,
        r.app_id ?? '',
        r.subject ?? '',
        redactionSummary(r),
        r.response_action ? `reply ${r.response_action} ${responseSummary(r)}` : '',
      ]
        .join(' ')
        .toLowerCase()
        .includes(q),
    )
  }, [traffic.data, filter])

  const totals = useMemo(() => {
    let redactions = 0
    let replyRedactions = 0
    let guarded = 0
    let blocked = 0
    let errors = 0
    let tokensIn = 0
    let tokensOut = 0
    const apps = new Set<string>()
    const added: number[] = []
    for (const r of rows) {
      redactions += r.redactions?.length ?? 0
      replyRedactions += r.response_redactions?.length ?? 0
      if (r.response_guard) guarded++
      if (r.action === 'block' || r.response_action === 'block') blocked++
      if (r.error) errors++
      tokensIn += r.tokens_in ?? 0
      tokensOut += r.tokens_out ?? 0
      if (r.app_id) apps.add(r.app_id)
      added.push(r.added_latency_ms)
    }
    added.sort((a, b) => a - b)
    const p95 = added.length ? added[Math.min(added.length - 1, Math.floor(added.length * 0.95))] : 0
    return { redactions, replyRedactions, guarded, blocked, errors, tokensIn, tokensOut, p95, apps: apps.size }
  }, [rows])

  return (
    <div>
      <PageHeader
        title="Gateway Traffic"
        subtitle="Every request that actually went through the proxy. Metadata only — types, field paths, offsets, counts; never a redacted value."
        actions={
          <>
            <input
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              placeholder="Filter app, route, model, action…"
              className="rounded-lg border border-line bg-panel2 px-3 py-1.5 text-sm text-fg placeholder:text-faint"
            />
            <button
              onClick={() => setLive((v) => !v)}
              className="rounded-lg border border-line px-3 py-1.5 text-sm text-muted transition hover:text-fg"
            >
              {live ? '⏸ Pause' : '▶ Live'}
            </button>
            <button
              onClick={() => traffic.refetch()}
              className="rounded-lg px-3 py-1.5 text-sm font-medium text-bg"
              style={{ background: 'var(--accent)' }}
            >
              Refresh
            </button>
          </>
        }
      />

      <ApiStateBanner error={traffic.error} hasData={!!traffic.data} className="mb-4" />
      <div className="mb-4 grid grid-cols-2 gap-3 md:grid-cols-6">

        <Tile label="Requests" value={fmtNum(rows.length)} />
        <Tile label="Apps" value={fmtNum(totals.apps)} />
        {/* The reply count appears only once a guarded gateway has reported:
            a bare "0" beside a gateway that relays replies untouched would
            read as "scanned, clean". */}
        <Tile
          label={totals.guarded ? 'Redactions · replies' : 'Redactions'}
          value={
            totals.guarded
              ? `${fmtNum(totals.redactions)} · ${fmtNum(totals.replyRedactions)}`
              : fmtNum(totals.redactions)
          }
        />
        <Tile
          label="Blocked / failed"
          value={`${fmtNum(totals.blocked)} / ${fmtNum(totals.errors)}`}
          tone={totals.blocked || totals.errors ? 'var(--red)' : undefined}
        />
        <Tile label="Tokens in / out" value={`${fmtNum(totals.tokensIn)} / ${fmtNum(totals.tokensOut)}`} />
        <Tile label="Added latency p95" value={`${fmtNum(totals.p95)} ms`} />
      </div>

      <div className="panel overflow-hidden">
        <div
          className={`grid ${COLS} gap-2 border-b border-line px-5 py-2 text-[10px] font-semibold uppercase tracking-wider text-faint`}
        >
          <span>When</span>
          <span>App</span>
          <span>Route</span>
          <span>Model</span>
          <span>Action</span>
          <span>Redactions</span>
          <span>Tokens</span>
          <span>Status</span>
          <span>Latency</span>
        </div>
        <div className="max-h-[64vh] overflow-auto">
          {rows.map((r) => (
            <div
              key={r.request_id}
              className={`grid ${COLS} items-center gap-2 border-b border-line px-5 py-2 text-sm last:border-0`}
            >
              <span className="text-xs text-faint" title={r.request_id}>
                {relativeTime(r.at, now)}
              </span>
              <span className="truncate font-mono text-[11px] text-fg" title={attributionTitle(r)}>
                {appLabel(r)}
                {r.baseline && <span className="ml-1 text-[10px] text-faint">{r.baseline}</span>}
                {r.requested_baseline && (
                  <span className="ml-1 text-[10px]" style={{ color: 'var(--amber)' }}>
                    ≠{r.requested_baseline}
                  </span>
                )}
              </span>
              <span className="truncate text-xs text-muted">
                {r.route}
                {r.stream && <span className="ml-1 text-[10px] text-faint">≋</span>}
              </span>
              <span className="truncate font-mono text-[11px] text-muted" title={r.model}>
                {r.model || '—'}
              </span>
              <span className="flex flex-wrap items-center gap-1">
                <ActionChip {...actionLabel(r)} />
                {(r.response_action || r.response_guard === 'unguardable') && (
                  <ActionChip
                    action={`↩ ${r.response_action ?? 'unread'}`}
                    color={ACTION_COLOR[r.response_action ?? 'error']}
                    title={responseTitle(r)}
                  />
                )}
              </span>
              <span
                className="truncate font-mono text-[11px]"
                title={[redactionSummary(r), responseSummary(r) && `in the reply: ${responseSummary(r)}`]
                  .filter(Boolean)
                  .join(' · ')}
              >
                {redactionSummary(r) || (!r.response_guard && <span className="text-faint">—</span>)}
                {responseSummary(r) && (
                  <span className="text-muted" data-testid="reply-redactions">
                    {redactionSummary(r) ? ' ' : ''}↩ {responseSummary(r)}
                  </span>
                )}
                {r.response_guard === 'scanned' && !r.response_action && (
                  <span className="text-[10px] text-faint" title={responseTitle(r)}>
                    {redactionSummary(r) ? ' ' : ''}↩ clean
                  </span>
                )}
              </span>
              <span className="font-mono text-[11px] text-muted">
                {r.tokens_in || r.tokens_out ? `${fmtNum(r.tokens_in ?? 0)}/${fmtNum(r.tokens_out ?? 0)}` : <span className="text-faint">—</span>}
              </span>
              <span
                className="font-mono text-[11px]"
                style={{ color: statusColor(r.upstream_status || r.gateway_status) }}
                title={r.gateway_status ? 'answered by the gateway, not the vendor' : undefined}
              >
                {r.upstream_status || r.gateway_status || '—'}
                {r.gateway_status ? <span className="text-faint"> gw</span> : null}
              </span>
              <span className="font-mono text-[11px] text-muted" title={`${r.added_latency_ms} ms added by the gateway`}>
                {fmtNum(r.latency_ms)}
                <span className="text-faint"> +{fmtNum(r.added_latency_ms)}</span>
              </span>
            </div>
          ))}
          {traffic.isLoading && <div className="h-40 animate-pulse" />}
          {traffic.data && !rows.length && (
            <div className="px-5 py-6 text-center text-sm text-faint">
              {filter
                ? 'No requests match that filter.'
                : 'No proxied requests yet. Point an app at the gateway and its traffic lands here.'}
            </div>
          )}
        </div>
      </div>

      <p className="mt-3 text-xs text-faint">
        Token counts are what the vendor reported for each request, not an estimate — a response without a usage block
        stays blank rather than being guessed at. Cost is deliberately absent: pricing belongs to whoever owns the
        vendor contract, not to the proxy. A <span className="font-mono">↩</span> marks the reply: what a gateway
        running the response guard found in the vendor's answer, and whether it masked it, cut the stream, or only
        reported it. No <span className="font-mono">↩</span> on a row means that reply was relayed unscanned — the
        guard is opt-in (<span className="font-mono">GATEWAY_RESPONSE_GUARD=on</span>).
      </p>
    </div>
  )
}

function Tile({ label, value, tone }: { label: string; value: string; tone?: string }) {
  return (
    <div className="panel px-4 py-3">
      <div className="text-[10px] font-semibold uppercase tracking-wider text-faint">{label}</div>
      <div className="mt-1 font-mono text-lg" style={tone ? { color: tone } : undefined}>
        {value}
      </div>
    </div>
  )
}
