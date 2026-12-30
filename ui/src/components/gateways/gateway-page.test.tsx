import { beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('zustand/middleware', () => ({ persist: (fn: unknown) => fn }))
vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return { ...actual, Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a> }
})

import { http, HttpResponse } from 'msw'
import userEvent from '@testing-library/user-event'
import { render, screen, waitFor } from '@/test/test-utils'
import { server } from '@/test/mocks/server'
import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import type { Gateway, GatewayDelivery } from '@/schemas/gateway'
import { GatewayPage } from './gateway-page'

const list = (items: unknown[]) => HttpResponse.json({ items, metadata: {} })

describe('GatewayPage', () => {
  beforeEach(() => {
    useAuthStore.setState({ ['token']: 'test-token' })
    useUIStore.setState({ namespace: 'default' })
  })
  it('renders switchboard inventory and durable ledgers', async () => {
    const gateway: Gateway = {
      metadata: { name: 'chat', namespace: 'default', generation: 1 },
      spec: { gatewayClassName: 'generic-chat', adapter: { endpoint: 'https://adapter.example' } },
      status: { ready: true, observedGeneration: 1, resolvedEndpoint: 'https://adapter.example', observedCapabilities: { adapterName: 'adapter', adapterVersion: 'v1', capabilities: { inboundText: true, outboundText: true, idempotentDelivery: true, interimDelivery: true } } },
    }
    const delivery: GatewayDelivery = {
      id: 'gdm-progress', namespace: 'default', gatewayName: 'chat', eventId: 'gev-task',
      taskName: 'gateway-task', kind: 'message', state: 'Pending', replyTarget: 'room', text: 'Working',
      attemptCount: 0, maxAttempts: 10, manualRetryCount: 0,
      nextAttemptAt: '2026-06-01T12:00:00Z', expiresAt: '2026-06-02T12:00:00Z',
      createdAt: '2026-06-01T12:00:00Z', updatedAt: '2026-06-01T12:00:00Z',
    }
    server.use(
      http.get('/api/v1/gateways', () => list([gateway])),
      http.get('/api/v1/gatewaybindings', () => list([])),
      http.get('/api/v1/gateway-events', () => list([])),
      http.get('/api/v1/gateway-deliveries', () => list([delivery])),
    )
    const user = userEvent.setup()
    render(<GatewayPage />)
    expect(await screen.findByRole('heading', { name: 'Gateways' })).toBeInTheDocument()
    expect(await screen.findByText('chat')).toBeInTheDocument()
    expect(screen.getByText('messages admitted')).toBeInTheDocument()
    expect(screen.getByText(/not the whole namespace/i)).toBeInTheDocument()
    expect(screen.getByText('idempotent delivery')).toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: 'Delivery outbox' }))
    expect(await screen.findByText('gdm-progress')).toBeInTheDocument()
    expect(screen.getByRole('cell', { name: 'message' })).toBeInTheDocument()
    expect(screen.getByText('Pending', { exact: true })).toBeInTheDocument()
  })

  it('navigates gateway event pages explicitly', async () => {
    const cursors: (string | null)[] = []
    server.use(
      http.get('/api/v1/gateways', () => list([])),
      http.get('/api/v1/gatewaybindings', () => list([])),
      http.get('/api/v1/gateway-events', ({ request }) => {
        const cursor = new URL(request.url).searchParams.get('continue') || null
        cursors.push(cursor)
        return HttpResponse.json({ items: [], metadata: cursor ? {} : { continue: 'next-events' } })
      }),
      http.get('/api/v1/gateway-deliveries', () => list([])),
    )
    const user = userEvent.setup()
    render(<GatewayPage />)

    await screen.findByText('No Gateways are configured in this namespace.')
    await user.click(screen.getByRole('tab', { name: 'Event ledger' }))
    const next = await screen.findByRole('button', { name: 'Next events page' })
    expect(next).toBeEnabled()
    await user.click(next)

    await waitFor(() => expect(cursors).toContain('next-events'))
    expect(screen.getByText('Page 2 · up to 100 records')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Previous events page' })).toBeEnabled()
  })

  it('keeps every operator tab reachable on narrow screens', async () => {
    server.use(
      http.get('/api/v1/gateways', () => list([])),
      http.get('/api/v1/gatewaybindings', () => list([])),
      http.get('/api/v1/gateway-events', () => list([])),
      http.get('/api/v1/gateway-deliveries', () => list([])),
    )

    render(<GatewayPage />)

    const tabs = await screen.findByRole('tablist', { name: 'Gateway operator views' })
    expect(tabs.parentElement).toHaveClass('overflow-x-auto')
    const outbox = screen.getByRole('tab', { name: 'Delivery outbox' })
    const scrollIntoView = vi.fn()
    outbox.scrollIntoView = scrollIntoView
    outbox.focus()
    expect(scrollIntoView).toHaveBeenCalledWith({ block: 'nearest', inline: 'nearest' })
  })

  it('does not present a stale Gateway status as Ready', async () => {
    server.use(
      http.get('/api/v1/gateways', () => list([{
        metadata: { name: 'reconciling-chat', namespace: 'default', generation: 7 },
        spec: { gatewayClassName: 'generic-chat', adapter: { endpoint: 'https://adapter.example' } },
        status: { ready: true, observedGeneration: 6, resolvedEndpoint: 'https://adapter.example' },
      }])),
      http.get('/api/v1/gatewaybindings', () => list([])),
      http.get('/api/v1/gateway-events', () => list([])),
      http.get('/api/v1/gateway-deliveries', () => list([])),
    )

    render(<GatewayPage />)

    expect(await screen.findByText('reconciling-chat')).toBeInTheDocument()
    expect(screen.getByText('NotReady')).toBeInTheDocument()
    expect(screen.getByText(/status generation 6 is stale for generation 7/i)).toBeInTheDocument()
    expect(screen.queryByText('Ready')).not.toBeInTheDocument()
  })

  it('shows a dash, not zero, for ledger counts that did not load', async () => {
    server.use(
      http.get('/api/v1/gateways', () => list([])),
      http.get('/api/v1/gatewaybindings', () => list([])),
      http.get('/api/v1/gateway-events', () => HttpResponse.text('ledger unavailable', { status: 500 })),
      http.get('/api/v1/gateway-deliveries', () => list([])),
    )
    render(<GatewayPage />)

    const stat = (note: string) => screen.getByText(note).closest('[data-slot="stat"]')
    await waitFor(() => expect(stat('reply still pending')).toHaveTextContent(/^0/))
    for (const note of ['messages admitted', 'waiting in session order', 'being worked on']) {
      expect(stat(note)).toHaveTextContent(/^—/)
    }
  })

  it('renders inventory failures instead of an empty-state claim', async () => {
    server.use(
      http.get('/api/v1/gateways', () => HttpResponse.text('inventory unavailable', { status: 500 })),
      http.get('/api/v1/gatewaybindings', () => list([])),
      http.get('/api/v1/gateway-events', () => list([])),
      http.get('/api/v1/gateway-deliveries', () => list([])),
    )

    render(<GatewayPage />)

    expect(await screen.findByText('Could not load Gateways')).toBeInTheDocument()
    expect(screen.getByText('inventory unavailable')).toBeInTheDocument()
    expect(screen.queryByText('No Gateways are configured in this namespace.')).not.toBeInTheDocument()
  })
})
