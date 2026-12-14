import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { Link2, Unplug } from 'lucide-react'
import { toast } from 'sonner'
import { api, isConflictError, isForbiddenError, isNotFoundError, isNotImplementedError, isUnauthorizedError } from '@/lib/api-client'
import {
  callbackReasonMessage, clearConsentCallback, completionCommand, isKubernetesNamespace, openAuthorizeURL, readCompletionToken,
  type Connection, type ConnectionAuthorizeResponse, type ConnectionMode, type ConnectorCallbackSearch, type ConnectorProvider,
} from '@/lib/connectors'
import { useUIStore } from '@/stores/ui'
import { PageHeader } from '@/components/layout/page-header'
import { Page } from '@/components/layout/page'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { cn } from '@/lib/utils'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ListAccessError } from '@/components/ui/list-access-error'

interface ConnectorsPageProps {
  search?: ConnectorCallbackSearch
  clearCallback?: () => void
}

interface CallbackNotice {
  tone: 'error' | 'info'
  text: string
  retry?: boolean
}

export function ConnectorsPage({ search, clearCallback }: ConnectorsPageProps) {
  const namespace = useUIStore((s) => s.namespace)
  const setNamespaceHeld = useUIStore((s) => s.setNamespaceHeld)
  const [callbackSpent, setCallbackSpent] = useState(false)
  const liveSearch: ConnectorCallbackSearch = callbackSpent ? {} : (search ?? {})
  const completing = liveSearch.status === 'pending' && Boolean(liveSearch.connection)
  const spend = () => {
    setCallbackSpent(true)
    clearCallback?.()
  }
  const completion = useConsentCompletion(namespace, liveSearch, spend)
  useEffect(() => {
    if (!completing) return
    setNamespaceHeld(true)
    return () => setNamespaceHeld(false)
  }, [completing, setNamespaceHeld])
  return <ConnectorsPageContent key={namespace} namespace={namespace} {...completion} />
}

function useConsentCompletion(namespace: string, search: ConnectorCallbackSearch, spend: () => void) {
  const queryClient = useQueryClient()
  const setNamespace = useUIStore((s) => s.setNamespace)
  const invalidate = (target: string) => queryClient.invalidateQueries({ queryKey: ['connections', target] })
  const returning = search.status === 'pending' && Boolean(search.connection)
  const [completionToken] = useState(() => (returning ? readCompletionToken() : null))
  const callbackNamespace = isKubernetesNamespace(search.namespace) ? search.namespace : undefined
  const completionNamespace = callbackNamespace || namespace
  const completionParams = completionNamespace ? { namespace: completionNamespace } : undefined
  const failedElsewhere = search.status === 'error' && callbackNamespace && callbackNamespace !== namespace ? callbackNamespace : undefined
  const [notice, setNotice] = useState<CallbackNotice | null>(() => {
    if (search.status === 'error') return { tone: 'error', text: callbackReasonMessage(search.reason) }
    if (returning && !completionToken) return { tone: 'error', text: 'The consent came back without a completion token. Start the link again.' }
    return null
  })
  const complete = useMutation({
    mutationFn: ({ name, completion }: { name: string; completion: string }) =>
      api.post<Connection>(`/connections/${encodeURIComponent(name)}/complete`, { completion }, completionParams),
    onSuccess: (connection) => {
      clearConsentCallback()
      spend()
      const linkedIn = connection.namespace || completionNamespace
      if (linkedIn && linkedIn !== namespace) {
        toast.success(`Linked ${connection.provider} (${connection.mode}) in ${linkedIn}`)
        void invalidate(linkedIn)
        setNotice(null)
        setNamespace(linkedIn)
        return
      }
      setNamespace(namespace)
      setNotice({ tone: 'info', text: `Linked ${connection.provider} (${connection.mode}).` })
      applyConnectionTo(queryClient, namespace, connection)
      void invalidate(namespace)
    },
    onError: (error: unknown) => {
      if (isConflictError(error) && !isRetryableConflict(error)) {
        clearConsentCallback()
        spend()
        setNotice({ tone: 'error', text: `This consent can no longer be finished (${errorText(error)}). Start the link again.` })
        return
      }
      if (isForbiddenError(error) && scopeDenied(error)) {
        setNotice({ tone: 'error', text: `Could not finish linking: ${errorText(error)}. This token lacks the scope your controller requires to manage linked accounts; finish with a token that carries it.`, retry: true })
        return
      }
      const command = completionCommand(search.connection, completionNamespace)
      const fallback = command ? `, or run: ${command}` : ''
      const hint = isForbiddenError(error) || isUnauthorizedError(error)
        ? ` Sign in as yourself and retry${fallback}.`
        : isNotFoundError(error)
          ? ` If you are signed in as someone else, sign in as the person who started this link and retry${fallback}.`
          : ''
      setNotice({ tone: 'error', text: `Could not finish linking: ${errorText(error)}.${hint}`, retry: true })
    },
  })
  const connection = search.connection
  const retry = notice?.retry && completionToken && connection
    ? () => complete.mutate({ name: connection, completion: completionToken })
    : undefined
  const attemptedRef = useRef(false)
  useEffect(() => {
    if (attemptedRef.current || !returning || !completionToken || !search.connection) return
    attemptedRef.current = true
    complete.mutate({ name: search.connection, completion: completionToken })
  }, [returning, completionToken, search.connection, complete])
  return { notice, retry, retrying: complete.isPending, failedElsewhere }
}

function ConnectorsPageContent({ namespace, notice, retry, retrying, failedElsewhere }: {
  namespace: string
  notice: CallbackNotice | null
  retry?: () => void
  retrying: boolean
  failedElsewhere?: string
}) {
  const queryClient = useQueryClient()
  const setNamespace = useUIStore((s) => s.setNamespace)
  const params = namespace ? { namespace } : undefined
  const providers = useQuery({
    queryKey: ['connectors', namespace],
    queryFn: () => api.get<{ items: ConnectorProvider[] }>('/connectors', params),
  })
  const expectations = useRef(new Map<string, (connection: Connection | undefined) => boolean>())
  const settleExpectations = (items: Connection[]) => {
    for (const [name, satisfied] of expectations.current) {
      if (satisfied(items.find((c) => c.name === name))) expectations.current.delete(name)
    }
  }
  const connections = useQuery({
    queryKey: ['connections', namespace],
    queryFn: async () => {
      const data = await api.get<{ items: Connection[] }>('/connections', params)
      settleExpectations(data.items)
      return data
    },
    refetchInterval: (query) => {
      const items = query.state.data?.items
      return items?.some((c) => c.state === 'Pending' || c.deleting) || expectations.current.size > 0 ? 5000 : false
    },
  })
  const invalidate = (target: string = namespace) => queryClient.invalidateQueries({ queryKey: ['connections', target] })
  const applyConnection = (connection: Connection) => applyConnectionTo(queryClient, namespace, connection)


  const openConsent = (result: ConnectionAuthorizeResponse & { authorizeURL: string }) => {
    const disclosed = providers.data?.items.find((p) => p.name === result.connection.provider)?.agentHost
    if (result.agentHost && !disclosed) {
      toast.info(`${result.connection.provider} now creates a Copilot environment on Orka. Read its notice, then connect again.`)
      void queryClient.invalidateQueries({ queryKey: ['connectors', namespace] })
      return
    }
    openAuthorizeURL(result.authorizeURL)
  }
  const start = useMutation({
    mutationFn: ({ provider, mode }: { provider: string; mode: ConnectionMode }) =>
      api.post<ConnectionAuthorizeResponse>('/connections', { provider, mode }, params),
    onSuccess: (result) => {
      if (result.authorizeURL) openConsent({ ...result, authorizeURL: result.authorizeURL })
      else {
        toast.success(`${result.connection.provider} is already linked`)
        invalidate()
      }
    },
    onError: (error: unknown) => toast.error(`Could not start linking: ${errorText(error)}`),
  })
  const changeMode = useMutation({
    mutationFn: ({ name, mode }: { name: string; mode: ConnectionMode }) =>
      api.put<ConnectionAuthorizeResponse>(`/connections/${encodeURIComponent(name)}`, { mode }, params),
    onSuccess: (result) => {
      if (result.authorizeURL) openConsent({ ...result, authorizeURL: result.authorizeURL })
      else {
        toast.success(`Mode set to ${result.connection.mode}`)
        const wanted = result.connection.mode
        applyConnection(result.connection)
        expectations.current.set(result.connection.name, (c) => c?.mode === wanted)
        void invalidate()
      }
    },
    onError: (error: unknown) => toast.error(`Could not change the mode: ${errorText(error)}`),
  })
  const reauthorize = useMutation({
    mutationFn: (name: string) => api.post<ConnectionAuthorizeResponse>(`/connections/${encodeURIComponent(name)}/authorize`, undefined, params),
    onSuccess: (result) => { if (result.authorizeURL) openConsent({ ...result, authorizeURL: result.authorizeURL }) },
    onError: (error: unknown) => toast.error(`Could not restart consent: ${errorText(error)}`),
  })
  const disconnect = useMutation({
    mutationFn: (name: string) => api.delete<void>(`/connections/${encodeURIComponent(name)}`, params),
    onSuccess: (_result, name) => {
      toast.success('Disconnect requested')
      queryClient.setQueryData<{ items: Connection[] }>(['connections', namespace], (current) =>
        current ? { items: current.items.map((c) => (c.name === name ? { ...c, deleting: true, ready: false } : c)) } : current)
      expectations.current.set(name, (c) => c === undefined)
      void invalidate()
    },
    onError: (error: unknown) => toast.error(`Could not disconnect: ${errorText(error)}`),
  })

  const busy = start.isPending || changeMode.isPending || reauthorize.isPending || disconnect.isPending
  const byProvider = new Map<string, Connection>()
  const extras: Connection[] = []
  for (const c of connections.data?.items ?? []) {
    if (byProvider.has(c.provider)) extras.push(c)
    else byProvider.set(c.provider, c)
  }
  const providerNames = new Set((providers.data?.items ?? []).map((p) => p.name))
  const retained = (connections.data?.items ?? []).filter((c) => !providerNames.has(c.provider))
  const duplicates = extras.filter((c) => providerNames.has(c.provider))
  const duplicated = new Set(duplicates.map((c) => c.provider))

  const statusKinds = (providers.data?.items ?? []).map((p) => connectionStatus(p, byProvider.get(p.name), duplicated.has(p.name)).kind)
  const countOf = (kind: StatusKind) => statusKinds.filter((k) => k === kind).length
  const showStats = !providers.isPending && !connections.isPending && !providers.error && !connections.error && statusKinds.length > 0

  return (
    <Page>
      <PageHeader
        eyebrow="Settings"
        title="Connectors"
        description="Link your own accounts so agents you start can act as you. Tokens stay in the controller; agents only ever see the results."
      />
      {notice && (
        <div role={notice.tone === 'error' ? 'alert' : 'status'}
          className={notice.tone === 'error' ? 'flex flex-wrap items-center gap-3 rounded-[10px] border-[1.5px] border-destructive bg-destructive/10 p-3 text-sm' : 'rounded-[10px] border border-border bg-bar p-3 text-sm'}>
          <span>{notice.text}</span>
          {retry && (
            <Button size="sm" variant="outline" disabled={retrying} onClick={retry}>Retry</Button>
          )}
          {failedElsewhere && (
            <Button size="sm" variant="outline" onClick={() => setNamespace(failedElsewhere)}>Switch to {failedElsewhere}</Button>
          )}
        </div>
      )}
      {showStats && (
        <StatStrip>
          <Stat value={countOf('linked')} label="Linked" tone="succeeded" />
          <Stat value={countOf('reconnect')} label="Needs reconnecting" tone="pending" />
          <Stat value={countOf('unlinked')} label="Not linked" />
          <Stat value={countOf('unavailable')} label="Unavailable" className="text-muted-foreground" />
        </StatStrip>
      )}
      {providers.isPending || connections.isPending ? (
        <div className="space-y-3" data-testid="connectors-loading">
          <Skeleton className="h-24 w-full" />
          <Skeleton className="h-24 w-full" />
        </div>
      ) : providers.error || connections.error ? (
        isNotImplementedError(providers.error ?? connections.error) ? (
          <EmptyState icon={Unplug} headline="Connectors are disabled on this controller"
            hint="An operator starts the controller with --connectors-enabled (and Task provenance admission) before accounts can be linked." />
        ) : isForbiddenError(providers.error ?? connections.error) ? (
          scopeDenied(providers.error ?? connections.error) ? (
            <EmptyState icon={Link2} headline="This token cannot read linked accounts"
              hint={`You are signed in, but this context token is not delegated the connector scope: ${errorText(providers.error ?? connections.error)}. Use a token that carries the scope your controller requires to read linked accounts.`} />
          ) : (
            <EmptyState icon={Link2} headline="Sign in as yourself to link accounts"
              hint="Linked accounts belong to a person. This token is not a personal identity (OIDC or context token), so there is nothing to link here." />
          )
        ) : (
          <ListAccessError error={providers.error ?? connections.error} resource="connectors" />
        )
      ) : (providers.data?.items.length ?? 0) === 0 && retained.length === 0 ? (
        <EmptyState icon={Unplug} headline="No connector providers"
          hint="An operator adds a ConnectorProvider (for example GitHub) before accounts can be linked." />
      ) : (
        <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,340px),1fr))] gap-4">
          {providers.data!.items.map((provider) => (
            <ProviderCard key={provider.name} provider={provider} connection={byProvider.get(provider.name)} busy={busy}
              duplicate={duplicated.has(provider.name)}
              onConnect={(mode) => start.mutate({ provider: provider.name, mode })}
              onChangeMode={(name, mode) => changeMode.mutate({ name, mode })}
              onReauthorize={(name) => reauthorize.mutate(name)}
              onDisconnect={(name) => disconnect.mutate(name)} />
          ))}
          {retained.map((connection) => (
            <RetainedConnectionCard key={connection.name} connection={connection} busy={busy}
              onDisconnect={(name) => disconnect.mutate(name)} />
          ))}
          {duplicates.map((connection) => (
            <RetainedConnectionCard key={connection.name} connection={connection} busy={busy} duplicate
              onDisconnect={(name) => disconnect.mutate(name)} />
          ))}
        </div>
      )}
    </Page>
  )
}

const cardClass = 'flex flex-col gap-4 rounded-[10px] border border-border bg-background p-5'
const toolTagClass = 'rounded-[4px] border border-border px-2 py-0.5 font-mono text-xs whitespace-nowrap'

function RetainedConnectionCard({ connection, busy, duplicate, onDisconnect }: { connection: Connection; busy: boolean; duplicate?: boolean; onDisconnect: (name: string) => void }) {
  return (
    <article className={cardClass}>
      <div className="flex flex-col items-start gap-2.5">
        <h2 className="text-[22px] leading-tight font-extrabold tracking-[-0.02em] [overflow-wrap:anywhere]">{connection.provider} · {connection.name}</h2>
        <Badge variant="outline">{connection.deleting ? 'Disconnecting…' : connection.state}</Badge>
        <p className="text-xs text-muted-foreground">{duplicate ? 'Extra link to this provider' : 'Provider no longer configured'}</p>
      </div>
      <p className="text-sm text-muted-foreground">
        {duplicate
          ? 'You hold more than one link to this provider; its tools will not run until the extra links are disconnected.'
          : connection.message || 'This provider was removed by an operator. The link keeps its tokens until you disconnect it.'}
      </p>
      {!connection.deleting && (
        <div className="mt-auto flex flex-wrap gap-2 border-t border-border pt-3.5">
          <Button size="sm" variant="destructive" disabled={busy} onClick={() => onDisconnect(connection.name)}>Disconnect</Button>
        </div>
      )}
    </article>
  )
}

interface ProviderCardProps {
  provider: ConnectorProvider
  connection?: Connection
  busy: boolean
  duplicate?: boolean
  onConnect: (mode: ConnectionMode) => void
  onChangeMode: (name: string, mode: ConnectionMode) => void
  onReauthorize: (name: string) => void
  onDisconnect: (name: string) => void
}

function ToolList({ label, tools }: { label: string; tools: string[] }) {
  return (
    <div className="flex flex-col gap-1.5">
      <span className="label-mono text-muted-foreground">{label}</span>
      <span className="flex flex-wrap gap-1.5">
        {tools.map((tool) => <span key={tool} className={toolTagClass}>{tool}</span>)}
      </span>
    </div>
  )
}

function ProviderCard({ provider, connection, busy, duplicate, onConnect, onChangeMode, onReauthorize, onDisconnect }: ProviderCardProps) {
  const title = provider.displayName || provider.name
  const readTools = provider.tools.filter((t) => t.class === 'read').map((t) => t.name)
  const writeTools = provider.tools.filter((t) => t.class === 'write').map((t) => t.name)
  const status = connectionStatus(provider, connection, duplicate)
  const showMessage = Boolean(connection?.message) && !duplicate && (connection?.state !== 'Ready' || !connection?.ready)
  return (
    <article data-testid={`connector-${provider.name}`}
      className={cn(cardClass, status.kind === 'reconnect' && 'border-[1.5px] border-status-pending')}>
      <div className="flex flex-wrap items-center gap-x-3.5 gap-y-2.5">
        <h2 className="text-[22px] leading-tight font-extrabold tracking-[-0.02em] [overflow-wrap:anywhere]">{title}</h2>
        <span className={toolTagClass}>{provider.name}</span>
        <span className="flex basis-full"><ConnectionBadge status={status} /></span>
      </div>
      {showMessage && <p className="rounded-md border border-border bg-well px-3 py-2.5 text-sm text-muted-foreground">{connection?.message}</p>}
      {(readTools.length > 0 || writeTools.length > 0) && (
        <div className="flex flex-col gap-3">
          {readTools.length > 0 && <ToolList label="Reads:" tools={readTools} />}
          {writeTools.length > 0 && <ToolList label="Writes (ask for approval):" tools={writeTools} />}
        </div>
      )}
      {provider.agentHost && (
        <p data-testid={`connector-${provider.name}-agent-host`} className="text-sm text-muted-foreground">
          Linking creates your Copilot environment on Orka. Code running there can read this account&apos;s token, whatever the link&apos;s mode.
        </p>
      )}
      <div className="mt-auto flex flex-wrap gap-2 border-t border-border pt-3.5 empty:hidden">
        {connection?.deleting ? (
          <p className="text-sm text-muted-foreground">Revoking tokens and removing the link.</p>
        ) : connection && duplicate ? (
          <>
            <p className="w-full text-sm text-muted-foreground">You hold more than one link to this provider; its tools will not run until the extra links are disconnected.</p>
            <Button size="sm" variant="destructive" disabled={busy} onClick={() => onDisconnect(connection.name)}>Disconnect</Button>
          </>
        ) : connection && !provider.ready ? (
          <>
            <p className="w-full text-sm text-muted-foreground">The provider is not accepted right now, so this link cannot be used or changed until it is.</p>
            <Button size="sm" variant="destructive" disabled={busy} onClick={() => onDisconnect(connection.name)}>Disconnect</Button>
          </>
        ) : connection ? (
          <>
            {connection.mode === 'readWrite' ? (
              <Button size="sm" variant="outline" disabled={busy} onClick={() => onChangeMode(connection.name, 'readOnly')}>Limit to reads</Button>
            ) : writeTools.length > 0 ? (
              <Button size="sm" variant="outline" disabled={busy} onClick={() => onChangeMode(connection.name, 'readWrite')}>Allow writes</Button>
            ) : null}
            {!connection.ready && (
              <Button size="sm" variant="outline" disabled={busy} onClick={() => onReauthorize(connection.name)}>Reconnect</Button>
            )}
            <Button size="sm" variant="destructive" disabled={busy} onClick={() => onDisconnect(connection.name)}>Disconnect</Button>
          </>
        ) : (
          <>
            <Button size="sm" disabled={busy || !provider.ready} onClick={() => onConnect('readOnly')}>Connect (read only)</Button>
            {writeTools.length > 0 && (
              <Button size="sm" variant="outline" disabled={busy || !provider.ready} onClick={() => onConnect('readWrite')}>Connect with writes</Button>
            )}
            {!provider.ready && <p className="w-full text-xs text-muted-foreground">This provider is not ready yet; ask an operator.</p>}
          </>
        )}
      </div>
    </article>
  )
}

type StatusKind = 'linked' | 'reconnect' | 'unlinked' | 'unavailable' | 'other'

interface ConnectionStatus {
  kind: StatusKind
  label: string
  variant: 'default' | 'secondary' | 'outline'
}

function connectionStatus(provider: ConnectorProvider, connection?: Connection, duplicate?: boolean): ConnectionStatus {
  if (!connection) return provider.ready
    ? { kind: 'unlinked', label: 'Not linked', variant: 'outline' }
    : { kind: 'unavailable', label: 'Unavailable', variant: 'outline' }
  if (connection.deleting) return { kind: 'other', label: 'Disconnecting…', variant: 'secondary' }
  if (duplicate) return { kind: 'other', label: 'Duplicate links', variant: 'secondary' }
  if (!provider.ready) return { kind: 'other', label: 'Linked · provider unavailable', variant: 'secondary' }
  if (connection.ready) return { kind: 'linked', label: connection.mode === 'readWrite' ? 'Linked · read and write' : 'Linked · read only', variant: 'default' }
  if (connection.state === 'Ready') return { kind: 'reconnect', label: 'Reconnect needed', variant: 'secondary' }
  return { kind: 'other', label: connection.state || 'Pending', variant: 'secondary' }
}

function ConnectionBadge({ status }: { status: ConnectionStatus }) {
  return (
    <Badge variant={status.variant}
      className={cn(status.kind === 'linked' && 'text-status-succeeded', status.kind === 'reconnect' && 'text-status-pending')}>
      {status.label}
    </Badge>
  )
}

function applyConnectionTo(queryClient: QueryClient, namespace: string, connection: Connection) {
  queryClient.setQueryData<{ items: Connection[] }>(['connections', namespace], (current) => {
    if (!current) return current
    const items = current.items.some((c) => c.name === connection.name)
      ? current.items.map((c) => (c.name === connection.name ? connection : c))
      : [...current.items, connection]
    return { items }
  })
}

function isRetryableConflict(error: unknown): boolean {
  return /retry/i.test(errorText(error))
}

function scopeDenied(error: unknown): boolean {
  return /not authorized/i.test(errorText(error))
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error)
}
