import { describe, it, expect, beforeEach, vi } from 'vitest'
import { fireEvent, render, screen } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => vi.fn(),
    useLocation: () => ({ pathname: '/tasks' }),
  }
})

vi.mock('@/hooks/use-task-logs', () => ({
  useTaskLogs: vi.fn(),
}))

import { useTaskLogs } from '@/hooks/use-task-logs'
import { StructuredLogViewer } from './structured-log-viewer'

const mockedUseTaskLogs = vi.mocked(useTaskLogs)

describe('StructuredLogViewer', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('shows no logs message when empty and not streaming', () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: [],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    expect(screen.getByText('No logs available yet.')).toBeInTheDocument()
  })

  it.each([
    { isLoading: true, empty: false },
    { isLoading: false, empty: true },
  ])('shows a placeholder for the first request and a steady empty state for later polls (loading $isLoading)', ({ isLoading, empty }) => {
    mockedUseTaskLogs.mockReturnValue({
      logs: [],
      isLoading,
      isStreaming: true,
      isLive: true,
      error: null,
      unavailable: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    expect(screen.queryAllByRole('status', { name: 'Loading logs' })).toHaveLength(empty ? 0 : 1)
    expect(screen.queryAllByText('No logs available yet.')).toHaveLength(empty ? 1 : 0)
    expect(screen.queryByRole('region', { name: 'Log output' })).not.toBeInTheDocument()
  })

  it('renders log lines', () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['[INFO] Starting process', '[ERROR] Something failed', '[DEBUG] Trace info'],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    const logLines = screen.getAllByTestId('log-line')
    expect(logLines).toHaveLength(3)
    expect(screen.getByText(/Starting process/)).toBeInTheDocument()
    expect(screen.getByText(/Something failed/)).toBeInTheDocument()
    expect(screen.getByText('(3 lines)')).toBeInTheDocument()
  })

  it.each([
    ['{"level":"info","msg":"error count is zero"}', 'text-foreground'],
    ['{"level":"INFO","msg":"warning and debug counts are zero"}', 'text-foreground'],
    ['{"level":"warn","msg":"error threshold approaching"}', 'text-yellow-600'],
    ['{"level":"WaRnInG","msg":"error threshold approaching"}', 'text-yellow-600'],
    ['{"level":"DEBUG","msg":"no error or warning"}', 'text-muted-foreground'],
    ['{"level":"ERROR","msg":"info request failed"}', 'text-red-600'],
    ['  {"level":"info","msg":"error count is zero"}', 'text-foreground'],
  ])('prioritizes the explicit JSON level in %s', (line, color) => {
    mockedUseTaskLogs.mockReturnValue({
      logs: [line],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    expect(screen.getByTestId('log-line')).toHaveClass(color)
  })

  it.each([
    ['[ERROR] Request failed', 'text-red-600'],
    ['[WARNING] Retrying request', 'text-yellow-600'],
    ['[DEBUG] Request details', 'text-muted-foreground'],
    ['[INFO] Request started', 'text-foreground'],
    ['Request started', 'text-foreground'],
    ['{"level":"info","msg":"error"', 'text-red-600'],
    ['{"level":"trace","msg":"warning threshold approaching"}', 'text-yellow-600'],
    ['{"msg":"error reading response"}', 'text-red-600'],
    ['{"level":42,"msg":"error reading response"}', 'text-red-600'],
    ['{"level":null,"msg":"debug details"}', 'text-muted-foreground'],
    ['["error"]', 'text-red-600'],
    ['"warning"', 'text-yellow-600'],
    ['null', 'text-foreground'],
  ])('preserves text fallback for %s', (line, color) => {
    mockedUseTaskLogs.mockReturnValue({
      logs: [line],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    expect(screen.getByTestId('log-line')).toHaveClass(color)
  })

  it('scrolls only the log container to the newest line, never the page', () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['line one', 'line two'],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })
    const originalScrollIntoView = Element.prototype.scrollIntoView
    const scrollIntoView = vi.fn()
    Element.prototype.scrollIntoView = scrollIntoView
    const scrollHeight = vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(2000)
    try {
      render(<StructuredLogViewer taskId="task-1" />)
      const output = screen.getByRole('region', { name: 'Log output' })
      expect(output).toHaveAttribute('tabindex', '0')
      expect(output).toHaveClass('overflow-auto')
      expect(output).toContainElement(screen.getAllByTestId('log-line')[1])
      expect(output.scrollTop).toBe(2000)
      expect(scrollIntoView).not.toHaveBeenCalled()
    } finally {
      scrollHeight.mockRestore()
      Element.prototype.scrollIntoView = originalScrollIntoView
    }
  })

  it('holds the lines being read while unpinned and offers a jump to the latest', async () => {
    const user = userEvent.setup()
    const hookResult = (logs: string[]) => ({
      logs,
      isStreaming: false,
      isLive: true,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })
    const lineTexts = () => screen.getAllByTestId('log-line').map((line) => line.textContent)
    mockedUseTaskLogs.mockReturnValue(hookResult(['first', 'second']))
    const scrollHeight = vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(2000)
    try {
      const { rerender } = render(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
      const output = screen.getByRole('region', { name: 'Log output' })
      output.scrollTop = 100
      fireEvent.scroll(output)
      expect(screen.getByRole('button', { name: 'Pin logs to bottom' })).not.toHaveClass('bg-primary')

      mockedUseTaskLogs.mockReturnValue(hookResult(['second', 'third']))
      rerender(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
      expect(lineTexts()).toEqual(['1first', '2second'])

      await user.click(screen.getByRole('button', { name: /jump to latest/i }))
      expect(lineTexts()).toEqual(['1second', '2third'])
      expect(screen.queryByRole('button', { name: /jump to latest/i })).not.toBeInTheDocument()
    } finally {
      scrollHeight.mockRestore()
    }
  })

  it('filters logs based on search input', async () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['[INFO] Starting process', '[ERROR] Something failed', '[DEBUG] Trace info'],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)

    const searchInput = screen.getByPlaceholderText('Filter logs...')
    const { default: userEvent } = await import('@testing-library/user-event')
    const user = userEvent.setup()
    await user.type(searchInput, 'ERROR')

    const logLines = screen.getAllByTestId('log-line')
    expect(logLines).toHaveLength(1)
    expect(screen.getByText(/Something failed/)).toBeInTheDocument()
  })

  it('keeps original row numbers and shows loaded counts while filtering', async () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['[INFO] Starting', '[INFO] Ready', '[ERROR] Request failed', '[ERROR] Request failed'],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    expect(screen.getByText('(4 lines)')).toBeInTheDocument()

    const searchInput = screen.getByPlaceholderText('Filter logs...')
    const { default: userEvent } = await import('@testing-library/user-event')
    const user = userEvent.setup()
    await user.type(searchInput, 'error')

    const logLines = screen.getAllByTestId('log-line')
    expect(logLines).toHaveLength(2)
    expect(screen.getByText('(2 of 4 loaded lines)')).toBeInTheDocument()
    expect(logLines[0]).toHaveTextContent('3')
    expect(logLines[1]).toHaveTextContent('4')
    expect(logLines[0]).toHaveTextContent('Request failed')
    expect(logLines[1]).toHaveTextContent('Request failed')
  })

  it('shows a no-matches message and clearing the filter restores all rows', async () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['[INFO] Starting', '[INFO] Ready', '[ERROR] Request failed', '[ERROR] Request failed'],
      isStreaming: false,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)

    const searchInput = screen.getByPlaceholderText('Filter logs...')
    const { default: userEvent } = await import('@testing-library/user-event')
    const user = userEvent.setup()
    await user.type(searchInput, 'zzz')

    expect(screen.getByTestId('log-no-matches')).toHaveTextContent('No matching lines for "zzz".')
    expect(screen.queryByTestId('log-line')).toBeNull()

    await user.click(screen.getByRole('button', { name: /clear filter/i }))

    expect(screen.queryByTestId('log-no-matches')).toBeNull()
    expect(screen.getAllByTestId('log-line')).toHaveLength(4)
    expect(screen.getByText('(4 lines)')).toBeInTheDocument()
  })

  it('shows error state with retry button', () => {
    const refetchFn = vi.fn()
    mockedUseTaskLogs.mockReturnValue({
      logs: [],
      isStreaming: false,
      isLive: false,
      error: 'Failed to fetch logs: Internal Server Error',
      refetch: refetchFn,
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    expect(screen.getByText('Failed to fetch logs: Internal Server Error')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /retry/i })).toBeInTheDocument()
  })

  it('keeps the loaded lines and the filter when a later poll fails', async () => {
    const user = userEvent.setup()
    const result = { logs: ['alpha', 'beta'], isStreaming: false, isLive: true, unavailable: null, refetch: vi.fn(), clear: vi.fn() }
    mockedUseTaskLogs.mockReturnValue({ ...result, error: null })
    const { rerender } = render(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    await user.type(screen.getByRole('textbox', { name: 'Filter logs' }), 'beta')

    mockedUseTaskLogs.mockReturnValue({ ...result, error: 'Failed to fetch logs: bad gateway' })
    rerender(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    expect(screen.getByRole('status')).toHaveTextContent('Failed to fetch logs: bad gateway. Showing the last loaded lines.')
    expect(screen.getAllByTestId('log-line').map((line) => line.textContent)).toEqual(['2beta'])
    expect(screen.getByRole('textbox', { name: 'Filter logs' })).toHaveFocus()
  })

  it('hides paused lines once the logs are forbidden', () => {
    const result = { isStreaming: false, isLive: true, unavailable: null, refetch: vi.fn(), clear: vi.fn() }
    mockedUseTaskLogs.mockReturnValue({ ...result, logs: ['secret line'], error: null, forbidden: false })
    const { rerender } = render(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    const output = screen.getByRole('region', { name: 'Log output' })
    Object.defineProperties(output, { scrollHeight: { value: 1000 }, clientHeight: { value: 100 } })
    fireEvent.scroll(output)

    mockedUseTaskLogs.mockReturnValue({ ...result, logs: ['next line'], error: null, forbidden: false })
    rerender(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    expect(screen.getByText('secret line')).toBeInTheDocument()

    mockedUseTaskLogs.mockReturnValue({ ...result, logs: [], error: 'Failed to fetch logs: not authorized', forbidden: true })
    rerender(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    expect(screen.queryByText('secret line')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /retry/i })).toBeInTheDocument()
  })

  it('explains a task with no pod logs instead of showing an error with Retry', async () => {
    const refetchFn = vi.fn()
    mockedUseTaskLogs.mockReturnValue({
      logs: [],
      isStreaming: false,
      isLive: false,
      error: null,
      unavailable: 'no pods found for task job',
      refetch: refetchFn,
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    expect(screen.getByText('No pod logs for this task')).toBeInTheDocument()
    expect(screen.getByText(/No pods found for task job\. Logs appear once the task's pod starts.*The Overview and Activity tabs show what they did\./)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /retry/i })).not.toBeInTheDocument()
    screen.getByRole('button', { name: /check again/i }).click()
    expect(refetchFn).toHaveBeenCalled()
  })

  it('gives line numbers a fixed width so text does not shift as numbers grow', () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: Array.from({ length: 120 }, (_, i) => (i === 3 ? '' : `line ${i + 1}`)),
      isStreaming: false,
      isLive: false,
      error: null,
      unavailable: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    const rows = screen.getAllByTestId('log-line')
    expect(rows).toHaveLength(120)
    const firstNumber = rows[0].querySelector('span')!
    const lastNumber = rows[119].querySelector('span')!
    expect(firstNumber).toHaveStyle({ width: '3ch' })
    expect(lastNumber).toHaveStyle({ width: '3ch' })
  })

  it('shows streaming indicator', () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['[INFO] Running...'],
      isStreaming: true,
      isLive: false,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" />)
    const streaming = screen.getByText('Streaming')
    expect(streaming).toBeInTheDocument()
    expect(streaming.className).toContain('text-live')
  })

  it('shows live indicator for running tasks', () => {
    mockedUseTaskLogs.mockReturnValue({
      logs: ['[INFO] Running...'],
      isStreaming: false,
      isLive: true,
      error: null,
      refetch: vi.fn(),
      clear: vi.fn(),
    })

    render(<StructuredLogViewer taskId="task-1" taskPhase="Running" />)
    const live = screen.getByText('Live')
    expect(live).toBeInTheDocument()
    expect(live.className).toContain('text-live')
    expect(live.querySelector('[class*="animate-pulse-live"]')).not.toBeNull()
  })
})
