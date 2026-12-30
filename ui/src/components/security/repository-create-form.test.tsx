import { describe, it, expect, beforeEach, vi } from 'vitest'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

const mockNavigate = vi.fn()
const mockUseAgentList = vi.fn()
const mockMutateAsync = vi.fn()
const mockUseSecretNames = vi.fn()

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>,
    useNavigate: () => mockNavigate,
  }
})

vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

vi.mock('@/hooks/use-security', () => ({
  useCreateRepositoryScan: () => ({ mutateAsync: mockMutateAsync, isPending: false }),
}))

vi.mock('@/hooks/use-secrets', () => ({
  useSecretNames: () => mockUseSecretNames(),
}))

vi.mock('@/hooks/use-agents', () => ({
  useAgentListAll: (...args: unknown[]) => mockUseAgentList(...args),
}))

if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as any
}

import userEvent from '@testing-library/user-event'
import { toast } from 'sonner'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import { act, render, screen, waitFor, within } from '@/test/test-utils'
import { useAuthStore } from '@/stores/auth'
import { ApiError } from '@/lib/api-client'
import { useUIStore } from '@/stores/ui'
import { RepositoryCreateForm } from './repository-create-form'

function installPointerPolyfills() {
  if (!HTMLElement.prototype.hasPointerCapture) HTMLElement.prototype.hasPointerCapture = () => false
  if (!HTMLElement.prototype.setPointerCapture) HTMLElement.prototype.setPointerCapture = () => {}
  if (!HTMLElement.prototype.releasePointerCapture) HTMLElement.prototype.releasePointerCapture = () => {}
  if (!HTMLElement.prototype.scrollIntoView) HTMLElement.prototype.scrollIntoView = () => {}
}

function withDefaultNamespaceAgents() {
  mockUseAgentList.mockImplementation(() => ({
    data: { items: [{ metadata: { name: 'security-agent' }, spec: { runtime: { type: 'claude' } } }] },
    isLoading: false,
  }))
}

async function fillRequiredFields(user: ReturnType<typeof userEvent.setup>, repoURL: string) {
  await user.type(screen.getByLabelText('Name'), 'payments-api')
  await user.type(screen.getByLabelText('GitHub repository URL'), repoURL)
  await user.click(screen.getByRole('combobox', { name: 'Analysis agent' }))
  await user.click(await screen.findByRole('option', { name: 'security-agent' }))
}

describe('RepositoryCreateForm', () => {
  beforeEach(() => {
    installPointerPolyfills()
    mockNavigate.mockReset()
    mockMutateAsync.mockReset()
    mockMutateAsync.mockResolvedValue({})
    mockUseSecretNames.mockReset()
    mockUseSecretNames.mockReturnValue({ data: { items: [] }, error: null, isLoading: false })
    vi.mocked(toast.error).mockClear()
    useUIStore.setState({ namespace: 'default', sidebarCollapsed: false, theme: 'light' })
    mockUseAgentList.mockImplementation((options?: { namespace?: string; enabled?: boolean }) => {
      if (options?.enabled === false) {
        return { data: undefined, isLoading: false }
      }

      const namespace = options?.namespace ?? useUIStore.getState().namespace
      if (namespace === 'orka-system') {
        return {
          data: { items: [{ metadata: { name: 'gpt54-assistant' }, spec: { runtime: { type: 'codex' } } }, { metadata: { name: 'assistant' }, spec: {} }] },
          isLoading: false,
        }
      }

      return {
        data: { items: [] },
        isLoading: false,
      }
    })
  })

  it('shows a namespace hint and lets the user switch to orka-system when agents only exist there', async () => {
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    expect(screen.getByText(/Showing agents with a runtime from the/i)).toBeInTheDocument()
    expect(screen.getByText(/No agents are available in this namespace/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Register repository' })).toBeDisabled()

    expect(screen.getByText(/1 agent\(s\) with a runtime are available in/)).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Switch to orka-system' }))

    expect(useUIStore.getState().namespace).toBe('orka-system')
  })

  it('offers only agents with a runtime for analysis and patching', async () => {
    mockUseAgentList.mockImplementation(() => ({
      data: {
        items: [
          { metadata: { name: 'assistant' }, spec: {} },
          { metadata: { name: 'claude-scanner' }, spec: { runtime: { type: 'claude' } } },
          { metadata: { name: 'external-scanner' }, spec: { runtime: { runtimeRef: { name: 'agentkit' } } } },
        ],
      },
      isLoading: false,
    }))
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await user.click(screen.getByRole('combobox', { name: 'Analysis agent' }))
    expect(await screen.findByRole('option', { name: 'claude-scanner' })).toBeInTheDocument()
    expect(screen.getByRole('option', { name: 'external-scanner' })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: 'assistant' })).not.toBeInTheDocument()
    await user.keyboard('{Escape}')

    await user.click(screen.getByRole('combobox', { name: 'Patch agent' }))
    expect(await screen.findByRole('option', { name: 'external-scanner' })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: 'assistant' })).not.toBeInTheDocument()
  })

  it('offers agents from every page of the namespace', async () => {
    const { useAgentListAll } = await vi.importActual<typeof import('@/hooks/use-agents')>('@/hooks/use-agents')
    mockUseAgentList.mockImplementation(useAgentListAll)
    useAuthStore.setState({ token: 'test-token' })
    server.use(
      http.get('/api/v1/agents', ({ request }) =>
        new URL(request.url).searchParams.get('continue') === 'next'
          ? HttpResponse.json({ items: [{ metadata: { name: 'late-scanner' }, spec: { runtime: { type: 'claude' } } }], metadata: {} })
          : HttpResponse.json({ items: [{ metadata: { name: 'assistant' }, spec: {} }], metadata: { continue: 'next' } }),
      ),
    )
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    const analysisAgent = screen.getByRole('combobox', { name: 'Analysis agent' })
    await waitFor(() => expect(analysisAgent).toBeEnabled())
    expect(screen.queryByText(/has a runtime/)).not.toBeInTheDocument()
    await user.click(analysisAgent)
    expect(await screen.findByRole('option', { name: 'late-scanner' })).toBeInTheDocument()
  })

  it('explains why native agents are not offered when none has a runtime', () => {
    mockUseAgentList.mockImplementation((options?: { namespace?: string; enabled?: boolean }) => {
      if (options?.enabled === false) return { data: undefined, isLoading: false }
      return { data: { items: [{ metadata: { name: 'assistant' }, spec: {} }] }, isLoading: false }
    })
    render(<RepositoryCreateForm />)

    expect(screen.getByText(/None of the 1 agent\(s\) in this namespace has a runtime/)).toBeInTheDocument()
    expect(screen.queryByText(/No agents are available in this namespace/)).not.toBeInTheDocument()
    expect(screen.getByText(/switch namespaces from the sidebar/)).toBeInTheDocument()
    expect(screen.getByRole('combobox', { name: 'Analysis agent' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Register repository' })).toBeDisabled()
  })

  it('reports a failed agent list instead of claiming the namespace has none', () => {
    mockUseAgentList.mockImplementation((options?: { enabled?: boolean }) => options?.enabled === false
      ? { data: undefined, isLoading: false, error: null }
      : { data: undefined, isLoading: false, error: new ApiError(500, 'agent cache unavailable') })
    render(<RepositoryCreateForm />)

    expect(screen.getByRole('alert')).toHaveTextContent('Could not load agents (agent cache unavailable).')
    expect(screen.queryByText(/No agents are available in this namespace/)).not.toBeInTheDocument()
    expect(screen.queryByText(/Create agents in this namespace/)).not.toBeInTheDocument()
  })

  it('names every field for assistive technology', () => {
    withDefaultNamespaceAgents()
    render(<RepositoryCreateForm />)

    for (const label of ['Name', 'Branch', 'GitHub repository URL', 'Schedule', 'Sub-path']) {
      expect(screen.getByRole('textbox', { name: label })).toBeInTheDocument()
    }
    expect(screen.getByRole('spinbutton', { name: 'History Window (days)' })).toBeInTheDocument()
    for (const label of ['Analysis agent', 'Patch agent', 'Git Secret', 'Validation mode']) {
      expect(screen.getByRole('combobox', { name: label })).toBeInTheDocument()
    }
  })

  it('keeps a long agent name inside its field instead of widening the card', async () => {
    const longName = 'repository-security-analysis-agent-with-a-very-long-name'
    mockUseAgentList.mockImplementation(() => ({
      data: { items: [{ metadata: { name: longName }, spec: { runtime: { type: 'claude' } } }] },
      isLoading: false,
    }))
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    for (const label of ['Analysis agent', 'Patch agent']) {
      await user.click(screen.getByRole('combobox', { name: label }))
      await user.click(await screen.findByRole('option', { name: longName }))
      const trigger = screen.getByRole('combobox', { name: label })
      expect(trigger).toHaveClass('w-full', 'max-w-full')
      expect(within(trigger).getByText(longName).closest('span.truncate')).toHaveClass('min-w-0')
    }
    expect(screen.getByRole('combobox', { name: 'Analysis agent' }).closest('.grid')).toHaveClass('grid-cols-1', 'md:grid-cols-2')
  })

  it.each([
    'https://gitlab.com/org/repo',
    'https://github.com/org/repo/pull/7',
    'https://token@github.com/org/repo',
  ])('refuses to register %s', async (repoURL) => {
    withDefaultNamespaceAgents()
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await fillRequiredFields(user, repoURL)
    await user.click(screen.getByRole('button', { name: 'Register repository' }))

    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('credential-free GitHub repository root'))
    expect(mockMutateAsync).not.toHaveBeenCalled()
  })

  it('refuses a schedule that is not a five-field cron expression', async () => {
    withDefaultNamespaceAgents()
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await fillRequiredFields(user, 'https://github.com/org/repo')
    const schedule = screen.getByLabelText('Schedule')
    await user.clear(schedule)
    await user.type(schedule, 'every 6 hours')
    await user.click(screen.getByRole('button', { name: 'Register repository' }))

    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('five-field cron expression'))
    expect(mockMutateAsync).not.toHaveBeenCalled()
  })

  it.each([
    ['@every 30s', 'needs an interval of at least 1m'],
    ['@every -5m', 'needs an interval of at least 1m'],
    ['@every 5 minutes', 'needs a Go duration after @every'],
  ])('refuses the @every schedule %s', async (value, message) => {
    withDefaultNamespaceAgents()
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await fillRequiredFields(user, 'https://github.com/org/repo')
    const schedule = screen.getByLabelText('Schedule')
    await user.clear(schedule)
    await user.type(schedule, value)
    await user.click(screen.getByRole('button', { name: 'Register repository' }))

    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining(message))
    expect(mockMutateAsync).not.toHaveBeenCalled()
  })

  it('refuses a schedule with an out-of-range field', async () => {
    withDefaultNamespaceAgents()
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await fillRequiredFields(user, 'https://github.com/org/repo')
    const schedule = screen.getByLabelText('Schedule')
    await user.clear(schedule)
    await user.type(schedule, '0 */6 * * 7')
    await user.click(screen.getByRole('button', { name: 'Register repository' }))

    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('in-range values'))
    expect(mockMutateAsync).not.toHaveBeenCalled()
  })

  it('drops agents and a Secret picked in another namespace', async () => {
    withDefaultNamespaceAgents()
    mockUseSecretNames.mockReturnValue({ data: { items: [{ name: 'default-token' }] }, error: null, isLoading: false })
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await fillRequiredFields(user, 'https://github.com/org/repo')
    await user.click(screen.getByRole('combobox', { name: 'Patch agent' }))
    await user.click(await screen.findByRole('option', { name: 'security-agent' }))
    await user.click(screen.getByRole('combobox', { name: 'Git Secret' }))
    await user.click(await screen.findByRole('option', { name: 'default-token' }))

    mockUseAgentList.mockImplementation(() => ({
      data: { items: [{ metadata: { name: 'staging-agent' }, spec: { runtime: { type: 'claude' } } }] },
      isLoading: false,
    }))
    mockUseSecretNames.mockReturnValue({ data: { items: [] }, error: null, isLoading: false })
    act(() => useUIStore.setState({ namespace: 'staging' }))

    await user.click(screen.getByRole('button', { name: 'Register repository' }))
    expect(toast.error).toHaveBeenCalledWith('Select an analysis agent before registering the repository')
    expect(mockMutateAsync).not.toHaveBeenCalled()

    await user.click(screen.getByRole('combobox', { name: 'Analysis agent' }))
    await user.click(await screen.findByRole('option', { name: 'staging-agent' }))
    await user.click(screen.getByRole('button', { name: 'Register repository' }))
    const [body] = mockMutateAsync.mock.calls[0] as [{ namespace: string; spec: Record<string, unknown> }]
    expect(body.namespace).toBe('staging')
    expect(body.spec.analysisAgentRef).toEqual({ name: 'staging-agent' })
    expect(body.spec.patchAgentRef).toBeUndefined()
    expect(body.spec.gitSecretRef).toBeUndefined()
  })

  it('registers a GitHub repository with a typed Secret name when Secrets cannot be listed', async () => {
    withDefaultNamespaceAgents()
    mockUseSecretNames.mockReturnValue({ data: undefined, error: new ApiError(403, 'forbidden'), isLoading: false })
    const user = userEvent.setup()
    render(<RepositoryCreateForm />)

    await fillRequiredFields(user, '  https://github.com/org/repo  ')
    expect(screen.getByText("You can't list Secrets; type the Secret name.")).toBeInTheDocument()
    await user.type(screen.getByRole('textbox', { name: 'Git Secret' }), 'repo-token')
    await user.click(screen.getByRole('button', { name: 'Register repository' }))

    expect(toast.error).not.toHaveBeenCalled()
    expect(mockMutateAsync).toHaveBeenCalledWith(expect.objectContaining({
      name: 'payments-api',
      spec: expect.objectContaining({
        repoURL: 'https://github.com/org/repo',
        schedule: '0 */6 * * *',
        analysisAgentRef: { name: 'security-agent' },
        gitSecretRef: { name: 'repo-token' },
      }),
    }))
  })
})
