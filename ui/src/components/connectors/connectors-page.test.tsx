import { describe, it, expect, beforeEach, vi } from 'vitest'
import { act, render, screen, waitFor, fireEvent, within } from '@/test/test-utils'
import { http, HttpResponse } from 'msw'
import { server } from '@/test/mocks/server'
import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import * as connectors from '@/lib/connectors'
import { useCallerNamespace } from '@/hooks/use-caller-namespace'
import { ConnectorsPage } from './connectors-page'

vi.mock('zustand/middleware', () => ({ persist: (fn: unknown) => fn }))

const API = '/api/v1'
const github = {
  name: 'github', namespace: 'orka-system', displayName: 'GitHub', ready: true,
  tools: [{ name: 'list_pull_requests', class: 'read' }, { name: 'create_pull_request', class: 'write' }],
}
const jira = { name: 'jira', namespace: 'orka-system', displayName: 'Jira', ready: false, tools: [{ name: 'jira_search', class: 'read' }] }
const linked = { name: 'github-abc', namespace: 'orka-system', provider: 'github', mode: 'readOnly', state: 'Ready', ready: true, linkedAt: '2026-09-28T10:00:00Z' }

function useProviders(items: unknown[], connections: unknown[] = []) {
  server.use(
    http.get(`${API}/connectors`, () => HttpResponse.json({ items })),
    http.get(`${API}/connections`, () => HttpResponse.json({ items: connections })),
  )
}

describe('ConnectorsPage', () => {
  beforeEach(() => {
    useUIStore.setState({ namespace: 'orka-system', sidebarCollapsed: false, theme: 'light', callerNamespace: null, namespacePicks: 0, namespaceHeld: false })
    useAuthStore.setState({ token: 'test-token' })
    window.history.replaceState(null, '', '/settings/connectors')
  })

  it('lists providers with link state and starts consent', async () => {
    const slack = { name: 'slack', namespace: 'orka-system', displayName: 'Slack', ready: true, tools: [{ name: 'slack_search', class: 'read' }] }
    useProviders([github, jira, slack], [linked, { ...linked, name: 'slack-abc', provider: 'slack' }])
    const open = vi.spyOn(connectors, 'openAuthorizeURL').mockImplementation(() => {})
    let posted: unknown
    server.use(http.post(`${API}/connections`, async ({ request }) => {
      posted = await request.json()
      return HttpResponse.json({ connection: { ...linked, provider: 'jira', name: 'jira-x', state: 'Pending', ready: false }, authorizeURL: 'https://jira.example.test/authorize?state=s' })
    }))
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    expect(screen.getAllByText('Linked · read only')).toHaveLength(2)
    expect(within(screen.getByTestId('connector-jira')).getByText('Unavailable')).toBeInTheDocument()
    expect(screen.getByText(/create_pull_request/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Allow writes' })).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: 'Disconnect' })).toHaveLength(2)
    expect(screen.getAllByRole('button', { name: 'Allow writes' })).toHaveLength(1)
    expect(screen.getByRole('button', { name: 'Connect (read only)' })).toBeDisabled()
    open.mockRestore()
    expect(posted).toBeUndefined()
  })

  it('says before consent that an agent-host provider gives code access to the token', async () => {
    useProviders([{ ...github, agentHost: true }, jira])
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    expect(screen.getByTestId('connector-github-agent-host')).toHaveTextContent(/Copilot environment on Orka/)
    expect(screen.queryByTestId('connector-jira-agent-host')).not.toBeInTheDocument()
  })

  it('shows the agent-host notice before opening consent when the provider changed under the page', async () => {
    let served = false
    server.use(
      http.get(`${API}/connectors`, () => HttpResponse.json({ items: [{ ...github, agentHost: served }] })),
      http.get(`${API}/connections`, () => HttpResponse.json({ items: [] })),
      http.post(`${API}/connections`, () => HttpResponse.json({
        connection: { ...linked, state: 'Pending', ready: false }, authorizeURL: 'https://github.com/login/oauth/authorize?state=s', agentHost: true,
      })),
    )
    const open = vi.spyOn(connectors, 'openAuthorizeURL').mockImplementation(() => {})
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    expect(screen.queryByTestId('connector-github-agent-host')).not.toBeInTheDocument()
    served = true
    fireEvent.click(screen.getByRole('button', { name: 'Connect (read only)' }))
    await waitFor(() => expect(screen.getByTestId('connector-github-agent-host')).toBeInTheDocument())
    expect(open).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: 'Connect (read only)' }))
    await waitFor(() => expect(open).toHaveBeenCalledWith('https://github.com/login/oauth/authorize?state=s'))
    open.mockRestore()
  })

  it('starts consent for a ready provider and sends the browser to the provider', async () => {
    useProviders([github])
    const open = vi.spyOn(connectors, 'openAuthorizeURL').mockImplementation(() => {})
    let posted: Record<string, unknown> | undefined
    server.use(http.post(`${API}/connections`, async ({ request }) => {
      posted = (await request.json()) as Record<string, unknown>
      return HttpResponse.json({ connection: { ...linked, state: 'Pending', ready: false, mode: 'readWrite' }, authorizeURL: 'https://github.com/login/oauth/authorize?state=s' })
    }))
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByRole('button', { name: 'Connect with writes' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Connect with writes' }))
    await waitFor(() => expect(open).toHaveBeenCalledWith('https://github.com/login/oauth/authorize?state=s'))
    expect(posted).toEqual({ provider: 'github', mode: 'readWrite' })
    open.mockRestore()
  })

  it('completes a consent from the callback fragment exactly once, in the sealed namespace', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=team-a#completion=one-time')
    const completions: { body: unknown; namespace: string | null }[] = []
    server.use(http.post(`${API}/connections/github-abc/complete`, async ({ request }) => {
      completions.push({ body: await request.json(), namespace: new URL(request.url).searchParams.get('namespace') })
      return HttpResponse.json({ ...linked, namespace: 'team-a', mode: 'readWrite' })
    }))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'team-a' }} />)
    await waitFor(() => expect(useUIStore.getState().namespace).toBe('team-a'))
    expect(completions).toEqual([{ body: { completion: 'one-time' }, namespace: 'team-a' }])
    expect(window.location.hash).toBe('')
    expect(window.location.search).toBe('')
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    expect(screen.queryByText(/without a completion token/)).not.toBeInTheDocument()
    expect(completions).toHaveLength(1)
  })

  it("finishes a consent once when the caller's namespace arrives while it completes", async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=team-a#completion=one-time')
    server.use(http.get(`${API}/auth/whoami`, () => HttpResponse.json({ namespace: 'team-b' })))
    const completions: unknown[] = []
    const pending: { release?: () => void } = {}
    server.use(http.post(`${API}/connections/github-abc/complete`, async ({ request }) => {
      completions.push(await request.json())
      await new Promise<void>((resolve) => { pending.release = resolve })
      return HttpResponse.json({ ...linked, namespace: 'team-a', mode: 'readWrite' })
    }))
    function SignedInConnectors() {
      useCallerNamespace()
      return <ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'team-a' }} />
    }
    render(<SignedInConnectors />)
    await waitFor(() => expect(useUIStore.getState().callerNamespace).toBe('team-b'))
    expect(useUIStore.getState().namespace).toBe('orka-system')
    pending.release?.()
    await waitFor(() => expect(useUIStore.getState().namespace).toBe('team-a'))
    expect(useUIStore.getState().namespaceHeld).toBe(false)
    expect(completions).toEqual([{ completion: 'one-time' }])
  })

  it("keeps a retryable completion failure in place when the caller's namespace arrives late", async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc#completion=one-time')
    const identity: { release?: () => void } = {}
    server.use(http.get(`${API}/auth/whoami`, () => new Promise<Response>((resolve) => {
      identity.release = () => resolve(HttpResponse.json({ namespace: 'team-b' }))
    })))
    let completions = 0
    server.use(http.post(`${API}/connections/github-abc/complete`, () => {
      completions += 1
      return new HttpResponse('connection not found', { status: 404 })
    }))
    function SignedInConnectors() {
      useCallerNamespace()
      return <ConnectorsPage search={{ status: 'pending', connection: 'github-abc' }} />
    }
    render(<SignedInConnectors />)
    expect(await screen.findByText(/Could not finish linking/)).toBeInTheDocument()
    identity.release?.()
    await waitFor(() => expect(useUIStore.getState().callerNamespace).toBe('team-b'))
    expect(useUIStore.getState().namespace).toBe('orka-system')
    expect(screen.getByText(/Could not finish linking/)).toBeInTheDocument()
    expect(completions).toBe(1)
  })

  it('submits a live consent once when the user switches namespace while it completes', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=team-a#completion=one-time')
    let completions = 0
    const pending: { release?: () => void } = {}
    server.use(http.post(`${API}/connections/github-abc/complete`, async () => {
      completions += 1
      await new Promise<void>((resolve) => { pending.release = resolve })
      return HttpResponse.json({ ...linked, namespace: 'team-a', mode: 'readWrite' })
    }))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'team-a' }} />)
    await waitFor(() => expect(pending.release).toBeDefined())
    act(() => useUIStore.getState().setNamespace('team-c'))
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    pending.release?.()
    await waitFor(() => expect(useUIStore.getState().namespace).toBe('team-a'))
    expect(completions).toBe(1)
    expect(window.location.hash).toBe('')
  })

  it("stays in the just-linked namespace when the caller's namespace arrives after the link", async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=orka-system#completion=one-time')
    const identity: { release?: () => void } = {}
    server.use(http.get(`${API}/auth/whoami`, () => new Promise<Response>((resolve) => {
      identity.release = () => resolve(HttpResponse.json({ namespace: 'team-b' }))
    })))
    server.use(http.post(`${API}/connections/github-abc/complete`, () => HttpResponse.json({ ...linked, mode: 'readWrite' })))
    function SignedInConnectors() {
      useCallerNamespace()
      return <ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'orka-system' }} />
    }
    render(<SignedInConnectors />)
    expect(await screen.findByText('Linked github (readWrite).')).toBeInTheDocument()
    identity.release?.()
    await waitFor(() => expect(useUIStore.getState().callerNamespace).toBe('team-b'))
    expect(useUIStore.getState().namespace).toBe('orka-system')
  })

  it('keeps the retryable failure and Retry when the user switches namespace before it fails', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=team-a#completion=one-time')
    let completions = 0
    const pending: { fail?: () => void } = {}
    server.use(http.post(`${API}/connections/github-abc/complete`, async () => {
      completions += 1
      if (completions === 1) {
        await new Promise<void>((resolve) => { pending.fail = resolve })
        return new HttpResponse('connection not found', { status: 404 })
      }
      return HttpResponse.json({ ...linked, namespace: 'team-a', mode: 'readWrite' })
    }))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'team-a' }} />)
    await waitFor(() => expect(pending.fail).toBeDefined())
    act(() => useUIStore.getState().setNamespace('team-c'))
    pending.fail?.()
    expect(await screen.findByText(/Could not finish linking/)).toBeInTheDocument()
    expect(completions).toBe(1)

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(useUIStore.getState().namespace).toBe('team-a'))
    expect(completions).toBe(2)
    expect(window.location.hash).toBe('')
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    expect(screen.queryByText(/Could not finish linking/)).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument()
  })

  it('keeps the retryable failure and Retry when the user switches namespace after it fails', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=team-a#completion=one-time')
    let completions = 0
    server.use(http.post(`${API}/connections/github-abc/complete`, () => {
      completions += 1
      return completions === 1
        ? new HttpResponse('connection not found', { status: 404 })
        : HttpResponse.json({ ...linked, namespace: 'team-a', mode: 'readWrite' })
    }))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'team-a' }} />)
    expect(await screen.findByText(/Could not finish linking/)).toBeInTheDocument()
    act(() => useUIStore.getState().setNamespace('team-c'))
    await waitFor(() => expect(screen.getByText('GitHub')).toBeInTheDocument())
    expect(screen.getByText(/Could not finish linking/)).toBeInTheDocument()
    expect(completions).toBe(1)

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(useUIStore.getState().namespace).toBe('team-a'))
    expect(completions).toBe(2)
  })

  it('withholds the CLI fallback when the callback names are not Kubernetes names', async () => {
    useProviders([github])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc%3B%20curl%20evil#completion=one-time')
    server.use(http.post(`${API}/connections/:name/complete`, () => new HttpResponse('not signed in', { status: 401 })))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc; curl evil' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('Sign in as yourself and retry.'))
    expect(screen.getByRole('alert')).not.toHaveTextContent('orka connection complete')
  })

  it('offers the sign-in and CLI fallback when completion answers not found', async () => {
    useProviders([github])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc#completion=one-time')
    server.use(http.post(`${API}/connections/github-abc/complete`, () => new HttpResponse('connection not found', { status: 404 })))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('sign in as the person who started this link'))
    expect(screen.getByRole('alert')).toHaveTextContent('orka connection complete github-abc')
    expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument()
  })

  it('names the namespace it tried in the CLI fallback when the callback namespace is invalid', async () => {
    useProviders([github])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc&namespace=Not_A_Namespace#completion=one-time')
    server.use(http.post(`${API}/connections/github-abc/complete`, () => new HttpResponse('connection not found', { status: 404 })))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc', namespace: 'Not_A_Namespace' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('orka connection complete github-abc --namespace orka-system'))
  })

  it('keeps the completion token for a retry when finishing fails', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc#completion=one-time')
    let attempts = 0
    server.use(http.post(`${API}/connections/github-abc/complete`, async () => {
      attempts += 1
      if (attempts === 1) return new HttpResponse('not signed in', { status: 401 })
      return HttpResponse.json({ ...linked, mode: 'readWrite' })
    }))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('orka connection complete github-abc'))
    expect(window.location.hash).toBe('#completion=one-time')
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Linked github (readWrite).'))
    expect(attempts).toBe(2)
    expect(window.location.hash).toBe('')
  })

  it('keeps a link whose provider is gone visible and disconnectable', async () => {
    useProviders([], [{ ...linked, name: 'gone-abc', provider: 'gone', state: 'Error', ready: false, message: 'provider gone not found' }])
    let deleted = ''
    server.use(http.delete(`${API}/connections/:name`, ({ params }) => { deleted = String(params.name); return new HttpResponse(null, { status: 204 }) }))
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Provider no longer configured')).toBeInTheDocument())
    expect(screen.queryByText('No connector providers')).not.toBeInTheDocument()
    expect(screen.getByText('provider gone not found')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }))
    await waitFor(() => expect(deleted).toBe('gone-abc'))
  })

  it('shows a link whose disconnect is still finishing and keeps polling it', async () => {
    let fetches = 0
    server.use(
      http.get(`${API}/connectors`, () => HttpResponse.json({ items: [github] })),
      http.get(`${API}/connections`, () => {
        fetches += 1
        return HttpResponse.json({ items: fetches < 2 ? [{ ...linked, deleting: true }] : [] })
      }),
    )
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Disconnecting…')).toBeInTheDocument())
    expect(screen.queryByRole('button', { name: 'Disconnect' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Reconnect' })).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Connect (read only)' })).toBeInTheDocument(), { timeout: 8000 })
  }, 12000)

  it('drops a consent the server will never accept again', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc#completion=stale')
    server.use(http.post(`${API}/connections/github-abc/complete`, () => new HttpResponse('completion superseded', { status: 409 })))
    const cleared = vi.fn()
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc' }} clearCallback={cleared} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('can no longer be finished'))
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument()
    expect(window.location.hash).toBe('')
    expect(window.location.search).toBe('')
    expect(cleared).toHaveBeenCalled()
  })

  it('keeps a retryable conflict retryable', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc#completion=one-time')
    let attempts = 0
    server.use(http.post(`${API}/connections/github-abc/complete`, () => {
      attempts += 1
      const message = attempts === 1 ? 'connection is not yet protected by the controller; retry shortly' : 'connector provider is not ready; retry shortly'
      return new HttpResponse(message, { status: 409 })
    }))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('retry shortly'))
    expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument()
    expect(window.location.hash).toBe('#completion=one-time')
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(attempts).toBe(2))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('provider is not ready'))
    expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument()
    expect(window.location.hash).toBe('#completion=one-time')
  })

  it('shows a link to an unaccepted provider as unusable', async () => {
    useProviders([{ ...github, ready: false }], [linked])
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Linked · provider unavailable')).toBeInTheDocument())
    expect(screen.queryByRole('button', { name: 'Allow writes' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Disconnect' })).toBeInTheDocument()
  })

  it('says so when connectors are disabled on the controller', async () => {
    server.use(
      http.get(`${API}/connectors`, () => new HttpResponse('connectors are not enabled on this controller', { status: 501 })),
      http.get(`${API}/connections`, () => new HttpResponse('connectors are not enabled on this controller', { status: 501 })),
    )
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Connectors are disabled on this controller')).toBeInTheDocument())
  })

  it('tells a scope-limited person what their token lacks', async () => {
    server.use(
      http.get(`${API}/connectors`, () => new HttpResponse('context token is not authorized for connectorsRead', { status: 403 })),
      http.get(`${API}/connections`, () => new HttpResponse('context token is not authorized for connectorsRead', { status: 403 })),
    )
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('This token cannot read linked accounts')).toBeInTheDocument())
    expect(screen.queryByText('Sign in as yourself to link accounts')).not.toBeInTheDocument()
    expect(screen.getByText(/scope your controller requires to read linked accounts/)).toBeInTheDocument()
    expect(screen.queryByText(/orka:connectors/)).not.toBeInTheDocument()
  })

  it('keeps polling after a mode change until the list shows the new mode', async () => {
    let lists = 0
    server.use(
      http.get(`${API}/connectors`, () => HttpResponse.json({ items: [github] })),
      http.get(`${API}/connections`, () => {
        lists += 1
        return HttpResponse.json({ items: [{ ...linked, mode: lists >= 3 ? 'readWrite' : 'readOnly' }] })
      }),
      http.put(`${API}/connections/github-abc`, () => HttpResponse.json({ connection: { ...linked, mode: 'readWrite' } })),
    )
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByRole('button', { name: 'Allow writes' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Allow writes' }))
    await waitFor(() => expect(lists).toBeGreaterThanOrEqual(3), { timeout: 12000 })
    await waitFor(() => expect(screen.getByRole('button', { name: 'Limit to reads' })).toBeInTheDocument(), { timeout: 3000 })
  }, 15000)

  it('shows an extra link to the same provider as disconnectable', async () => {
    useProviders([github], [linked, { ...linked, name: 'my-second-github-link' }])
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Extra link to this provider')).toBeInTheDocument())
    expect(screen.getByText(/github · my-second-github-link/)).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: 'Disconnect' })).toHaveLength(2)
    expect(screen.getByText('Duplicate links')).toBeInTheDocument()
    expect(screen.queryByText('Linked · read only')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Allow writes' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Reconnect' })).not.toBeInTheDocument()
  })

  it('offers a reconnect for a Ready link the API reports unusable', async () => {
    useProviders([github], [{ ...linked, ready: false, message: 'the provider changed since you consented; reconnect this link before its tools can run' }])
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Reconnect needed')).toBeInTheDocument())
    expect(screen.queryByText('Linked · read only')).not.toBeInTheDocument()
    expect(screen.getByText(/changed since you consented/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Reconnect' })).toBeInTheDocument()
  })

  it('explains a failed callback', async () => {
    useProviders([github])
    render(<ConnectorsPage search={{ status: 'error', reason: 'scopes_denied' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('fewer permissions'))
  })

  it('ignores a callback namespace that is not a Kubernetes namespace', async () => {
    useProviders([github])
    render(<ConnectorsPage search={{ status: 'error', reason: 'access_denied', connection: 'github-abc', namespace: 'Not A Namespace!' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('cancelled'))
    expect(useUIStore.getState().namespace).toBe('orka-system')
  })

  it('offers, but never makes, a switch to the namespace of a failed callback', async () => {
    useProviders([github])
    render(<ConnectorsPage search={{ status: 'error', reason: 'access_denied', connection: 'github-abc', namespace: 'team-a' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('cancelled'))
    expect(useUIStore.getState().namespace).toBe('orka-system')
    fireEvent.click(screen.getByRole('button', { name: 'Switch to team-a' }))
    await waitFor(() => expect(useUIStore.getState().namespace).toBe('team-a'))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('cancelled'))
    expect(screen.queryByRole('button', { name: /Switch to/ })).not.toBeInTheDocument()
  })

  it('explains the missing manage scope when completion is refused for it', async () => {
    useProviders([github], [{ ...linked, state: 'Pending', ready: false }])
    window.history.replaceState(null, '', '/settings/connectors?status=pending&connection=github-abc#completion=one-time')
    server.use(http.post(`${API}/connections/github-abc/complete`, () => new HttpResponse('context token is not authorized for connectorsManage', { status: 403 })))
    render(<ConnectorsPage search={{ status: 'pending', connection: 'github-abc' }} />)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('scope your controller requires to manage linked accounts'))
    expect(screen.getByRole('alert')).not.toHaveTextContent('orka:connectors')
    expect(screen.getByRole('alert')).not.toHaveTextContent('orka connection complete')
    expect(screen.getByRole('alert')).not.toHaveTextContent('Sign in as yourself')
  })

  it('tells a non-person token there is nothing to link', async () => {
    server.use(
      http.get(`${API}/connectors`, () => new HttpResponse('connector endpoints require a verified person', { status: 403 })),
      http.get(`${API}/connections`, () => new HttpResponse('connector endpoints require a verified person', { status: 403 })),
    )
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByText('Sign in as yourself to link accounts')).toBeInTheDocument())
  })

  it('disconnects a linked account', async () => {
    useProviders([github], [linked])
    let deleted = ''
    server.use(http.delete(`${API}/connections/:name`, ({ params }) => {
      deleted = String(params.name)
      return new HttpResponse(null, { status: 204 })
    }))
    render(<ConnectorsPage />)
    await waitFor(() => expect(screen.getByRole('button', { name: 'Disconnect' })).toBeEnabled())
    fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }))
    await waitFor(() => expect(deleted).toBe('github-abc'))
  })
})
