import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'

const mockUseRepositoryMonitors = vi.fn()
const mockUseRunRepositoryMonitor = vi.fn()

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => {
      const { params, ...anchorProps } = props
      void params
      return <a href={to} {...anchorProps}>{children}</a>
    },
  }
})

vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

vi.mock('@/hooks/use-monitors', () => ({
  useRepositoryMonitors: () => mockUseRepositoryMonitors(),
  useRunRepositoryMonitor: (...args: unknown[]) => mockUseRunRepositoryMonitor(...args),
}))

import { render, screen } from '@/test/test-utils'
import { fireEvent } from '@testing-library/react'
import { toast } from 'sonner'
import { ApiError } from '@/lib/api-client'
import type { RepositoryMonitor } from '@/schemas/monitor'
import { RepositoryMonitorList } from './repository-monitor-list'

function monitor(overrides: Partial<RepositoryMonitor> = {}): RepositoryMonitor {
  return {
    metadata: { name: 'repo-monitor', namespace: 'default' },
    spec: {
      repoURL: 'https://github.com/orka-agents/orka',
      owner: 'orka-agents',
      repository: 'orka',
      branch: 'main',
      schedule: '*/15 * * * *',
    },
    status: {
      phase: 'Ready',
      pendingReviews: 2,
      activeRepairs: 1,
      openPullRequests: 4,
      lastRunTime: '2026-05-07T23:59:30Z',
    },
    ...overrides,
  }
}

describe('RepositoryMonitorList', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-05-08T00:00:00Z'))
    mockUseRepositoryMonitors.mockReset()
    mockUseRunRepositoryMonitor.mockReset()
    mockUseRunRepositoryMonitor.mockReturnValue({ mutate: vi.fn(), isPending: false })
    vi.mocked(toast.success).mockClear()
    vi.mocked(toast.error).mockClear()
  })

  afterEach(() => {
    vi.useRealTimers()
  })


  it('links to the create form from the empty state', () => {
    mockUseRepositoryMonitors.mockReturnValue({
      isLoading: false,
      data: { items: [] },
    })

    render(<RepositoryMonitorList />)

    expect(screen.getByText('No repository monitors configured.')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /New monitor/i })).toHaveAttribute('href', '/monitors/create/new')
    expect(screen.getByRole('link', { name: /Create repository monitor/i })).toHaveAttribute('href', '/monitors/create/new')
  })

  it('renders repository monitor status and last run time', () => {
    mockUseRepositoryMonitors.mockReturnValue({
      isLoading: false,
      data: { items: [monitor()] },
    })

    render(<RepositoryMonitorList />)

    expect(screen.getByRole('link', { name: 'repo-monitor' })).toBeInTheDocument()
    expect(screen.getByText('orka-agents/orka · main')).toBeInTheDocument()
    expect(screen.getByText('*/15 * * * *')).toBeInTheDocument()
    const row = screen.getByRole('row', { name: /repo-monitor/ })
    expect(row.querySelector('[data-l="Reviews"]')).toHaveTextContent('2')
    expect(row.querySelector('[data-l="Repairs"]')).toHaveTextContent('1')
    expect(row.querySelector('[data-l="Open PRs"]')).toHaveTextContent('4')
    expect(screen.getByText('30s ago')).toBeInTheDocument()
  })

  it('derives the repository display name for CRD-created monitors', () => {
    mockUseRepositoryMonitors.mockReturnValue({
      isLoading: false,
      data: { items: [monitor({ spec: { repoURL: 'git@github.com:orka-agents/orka.git' } })] },
    })

    render(<RepositoryMonitorList />)

    expect(screen.getByText('orka-agents/orka · main')).toBeInTheDocument()
    expect(screen.getByText('manual')).toBeInTheDocument()
    expect(screen.queryByText(/undefined/)).not.toBeInTheDocument()
  })

  it.each([[[]], [[monitor()]]])('renders link actions as one tab stop (%#)', (items) => {
    mockUseRepositoryMonitors.mockReturnValue({ isLoading: false, data: { items } })
    const { container } = render(<RepositoryMonitorList />)

    expect(screen.getByRole('link', { name: 'New monitor' })).toBeInTheDocument()
    expect(container.querySelectorAll('a button')).toHaveLength(0)
  })

  it('names row actions after their monitor', () => {
    mockUseRepositoryMonitors.mockReturnValue({ isLoading: false, data: { items: [monitor({ metadata: { name: 'orka-main' } }), monitor({ metadata: { name: 'orka-nightly' } })] } })
    render(<RepositoryMonitorList />)

    expect(screen.getByRole('link', { name: 'Open orka-nightly' })).toHaveTextContent('Open')
    expect(screen.getByRole('button', { name: 'Run orka-nightly' })).toHaveTextContent('Run')
  })

  it('titles each row with the monitor name so monitors of one repository stay distinct', () => {
    mockUseRepositoryMonitors.mockReturnValue({
      isLoading: false,
      data: {
        items: [
          monitor({ metadata: { name: 'orka-main', namespace: 'default' } }),
          monitor({ metadata: { name: 'orka-nightly', namespace: 'default' } }),
        ],
      },
    })

    render(<RepositoryMonitorList />)

    expect(screen.getByRole('link', { name: 'orka-main' })).toHaveAttribute('href', '/monitors/$monitorId')
    expect(screen.getByRole('link', { name: 'orka-nightly' })).toBeInTheDocument()
    expect(screen.getAllByText('orka-agents/orka · main')).toHaveLength(2)
  })

  it('names the Ready=False reason on an errored monitor row', () => {
    const errored = monitor({
      status: {
        phase: 'Error',
        conditions: [{ type: 'Ready', status: 'False', reason: 'InvalidSchedule', message: 'end of range (61) above maximum (59): 61' }],
      } as RepositoryMonitor['status'],
    })
    mockUseRepositoryMonitors.mockReturnValue({ isLoading: false, data: { items: [errored] } })

    render(<RepositoryMonitorList />)

    expect(screen.getByText('InvalidSchedule')).toHaveAttribute('title', 'end of range (61) above maximum (59): 61')
  })

  it('adds no reason to a suspended monitor row', () => {
    const suspended = monitor({
      status: {
        phase: 'Suspended',
        conditions: [{ type: 'Ready', status: 'False', reason: 'Suspended', message: 'Repository monitor scheduled runs are suspended' }],
      } as RepositoryMonitor['status'],
    })
    mockUseRepositoryMonitors.mockReturnValue({ isLoading: false, data: { items: [suspended] } })

    render(<RepositoryMonitorList />)

    expect(screen.getAllByText('Suspended')).toHaveLength(1)
  })

  it('runs a monitor from the list action', () => {
    const mutate = vi.fn()
    mockUseRunRepositoryMonitor.mockReturnValue({ mutate, isPending: false })
    mockUseRepositoryMonitors.mockReturnValue({
      isLoading: false,
      data: { items: [monitor()] },
    })

    render(<RepositoryMonitorList />)

    fireEvent.click(screen.getByRole('button', { name: /run/i }))

    expect(mutate).toHaveBeenCalledTimes(1)
    expect(mockUseRunRepositoryMonitor).toHaveBeenCalledWith('repo-monitor')
  })

  it('confirms a started run', () => {
    const mutate = vi.fn((_vars: unknown, options: { onSuccess: () => void }) => options.onSuccess())
    mockUseRunRepositoryMonitor.mockReturnValue({ mutate, isPending: false })
    mockUseRepositoryMonitors.mockReturnValue({ isLoading: false, data: { items: [monitor()] } })

    render(<RepositoryMonitorList />)
    fireEvent.click(screen.getByRole('button', { name: /run/i }))

    expect(toast.success).toHaveBeenCalledWith('Run of repo-monitor started')
  })

  it('reports a refused run with the server message', () => {
    const forbidden = new ApiError(403, '{"error":{"code":403,"message":"not authorized to run monitors"}}')
    const mutate = vi.fn((_vars: unknown, options: { onError: (error: unknown) => void }) => options.onError(forbidden))
    mockUseRunRepositoryMonitor.mockReturnValue({ mutate, isPending: false })
    mockUseRepositoryMonitors.mockReturnValue({ isLoading: false, data: { items: [monitor()] } })

    render(<RepositoryMonitorList />)
    fireEvent.click(screen.getByRole('button', { name: /run/i }))

    expect(toast.error).toHaveBeenCalledWith('Failed to start monitor run: not authorized to run monitors')
    expect(toast.success).not.toHaveBeenCalled()
  })
})
