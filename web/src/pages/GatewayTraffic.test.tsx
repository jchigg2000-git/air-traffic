import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, screen } from '@testing-library/react'
import { renderPage } from '../test/renderPage.tsx'
import type { GatewayRequest } from '../lib/api.ts'

// The reply's half of a row must read as the reply's, and a row from a gateway
// that never scanned the reply must not look like one that scanned it clean.

const row = (over: Partial<GatewayRequest>): GatewayRequest => ({
  request_id: 'gw-1',
  route: 'anthropic',
  action: 'pass',
  latency_ms: 12,
  added_latency_ms: 1,
  at: '2026-12-03T12:00:00Z',
  ...over,
})

const ROWS: GatewayRequest[] = [
  row({
    request_id: 'gw-masked-reply',
    stream: true,
    response_guard: 'scanned',
    response_action: 'mask',
    response_redactions: [
      { path: 'content[0].text', type: 'SSN', start: 32, end: 43, detector: 'regex', confidence: 0.9 },
      { path: 'content[0].text', type: 'EMAIL', start: 77, end: 99, detector: 'regex', confidence: 0.95 },
    ],
  }),
  row({ request_id: 'gw-clean-reply', response_guard: 'scanned' }),
  row({ request_id: 'gw-unguarded' }),
]

vi.mock('../lib/api.ts', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../lib/api.ts')>()
  return { ...actual, api: { gatewayRequests: () => Promise.resolve(ROWS) } }
})

const { default: GatewayTraffic } = await import('./GatewayTraffic.tsx')

afterEach(cleanup)

describe('Gateway Traffic — response guard', () => {
  it('shows what was masked in the reply, apart from the request verdict', async () => {
    renderPage(<GatewayTraffic />)
    const reply = await screen.findByTestId('reply-redactions')
    expect(reply).toHaveTextContent('↩ EMAIL×1, SSN×1')
    expect(screen.getByText('↩ mask')).toHaveAttribute(
      'title',
      "Masked in the vendor's reply before it reached the caller: EMAIL×1, SSN×1.",
    )
    // The request itself was clean, and still says so.
    expect(screen.getAllByText('pass').length).toBe(3)
  })

  it('marks a scanned-clean reply, and leaves an unscanned one unmarked', async () => {
    renderPage(<GatewayTraffic />)
    await screen.findByTestId('reply-redactions')
    // Exactly one row is "↩ clean": the guarded one that found nothing. The
    // third row's gateway relayed the reply untouched and claims nothing.
    expect(screen.getAllByText('↩ clean').length).toBe(1)
    expect(screen.getByText('Redactions · replies')).toBeInTheDocument()
  })
})
