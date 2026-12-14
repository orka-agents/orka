import { Link } from '@tanstack/react-router'
import { SectionHeader } from '@/components/ui/section-header'
import { DefinitionList } from '@/components/ui/definition-list'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Page } from '@/components/layout/page'
import { cn } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { Activity, ArrowLeft, SearchX, ShieldCheck, type LucideIcon } from 'lucide-react'
import { PageHeader } from '@/components/layout/page-header'
import { useTool } from '@/hooks/use-tools'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'

const codeClassName = 'max-h-96 overflow-auto rounded-lg bg-code p-5 font-mono text-[13px] leading-[1.65] text-code-foreground whitespace-pre-wrap [overflow-wrap:anywhere] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring'

function Panel({ title, caption, wide = false, children }: {
  title: string
  caption?: React.ReactNode
  wide?: boolean
  children: React.ReactNode
}) {
  return (
    <section className={cn('flex flex-col gap-3.5', wide ? 'min-w-0 basis-full' : 'min-w-[min(100%,260px)] flex-1')}>
      <SectionHeader title={title} caption={caption} />
      {children}
    </section>
  )
}

interface ParameterRow {
  name: string
  type: string
  rule: string
  description: string
}

function parameterRows(schema: unknown): ParameterRow[] {
  if (!schema || typeof schema !== 'object') return []
  const { properties, required } = schema as { properties?: unknown; required?: unknown }
  if (!properties || typeof properties !== 'object') return []
  const requiredNames = Array.isArray(required) ? required : []
  return Object.entries(properties as Record<string, unknown>).map(([name, raw]) => {
    const prop = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>
    const enumValues = Array.isArray(prop.enum) ? prop.enum.map(String).join(' | ') : ''
    const type = enumValues || (Array.isArray(prop.type) ? prop.type.join(' | ') : typeof prop.type === 'string' ? prop.type : '-')
    const rule = requiredNames.includes(name) ? 'Required' : prop.default !== undefined ? `Default ${String(prop.default)}` : 'Optional'
    return { name, type, rule, description: typeof prop.description === 'string' ? prop.description : '-' }
  })
}

function Tag({ children }: { children: React.ReactNode }) {
  return <span className="whitespace-nowrap rounded-sm border border-border px-2 py-0.5 font-mono text-xs font-medium">{children}</span>
}

function ToolUnavailable({ title, icon, headline, hint, alert = false }: {
  title: string
  icon: LucideIcon
  headline: string
  hint: string
  alert?: boolean
}) {
  return (
    <Page>
      <PageHeader title={title} />
      <div role={alert ? 'alert' : undefined}>
        <EmptyState
          icon={icon}
          tone={alert ? 'error' : 'default'}
          headline={headline}
          hint={hint}
          action={
            <Button asChild variant="outline" size="sm">
              <Link to="/tools"><ArrowLeft className="h-4 w-4" /> Back to tools</Link>
            </Button>
          }
        />
      </div>
    </Page>
  )
}

export function ToolDetail({ toolName }: { toolName: string }) {
  const { data: tool, isLoading, error } = useTool(toolName)

  if (isLoading) {
    return <Page><Skeleton className="h-8 w-64" /><Skeleton className="h-64 w-full" /></Page>
  }

  const missing = isNotFoundError(error)
  const forbidden = isForbiddenError(error)
  if (forbidden || (error && !missing && !tool)) {
    const message = error instanceof Error ? error.message : ''
    return (
      <ToolUnavailable
        alert
        title="Could not load tool"
        icon={forbidden ? ShieldCheck : Activity}
        headline={forbidden ? 'Not authorized to view tools' : `Tool "${toolName}" failed to load`}
        hint={forbidden
          ? `Your token lacks tools read permission${message ? ` (${message})` : ''}.`
          : message || 'The tool request failed.'}
      />
    )
  }

  if (missing || !tool) {
    return (
      <ToolUnavailable
        title="Tool not found"
        icon={SearchX}
        headline={`No tool named "${toolName}"`}
        hint="It may have been deleted, or it belongs to another namespace."
      />
    )
  }

  const isBuiltin = 'builtin' in tool && (tool as Record<string, unknown>).builtin === true
  const httpConfig = !isBuiltin ? tool.spec?.http : undefined
  const mcpConfig = !isBuiltin ? tool.spec?.mcp : undefined
  const actor = !isBuiltin ? tool.status?.actor : undefined
  const rawParameters = isBuiltin ? (tool as Record<string, unknown>).parameters : tool.spec?.parameters
  const parameters =
    rawParameters && typeof rawParameters === 'object' && Object.keys(rawParameters as object).length > 0
      ? rawParameters
      : undefined
  const rows = parameterRows(parameters)
  const ref = (r?: { namespace?: string; name?: string }) => [r?.namespace, r?.name].filter(Boolean).join('/') || 'default'

  const httpItems = httpConfig ? [
    ...(httpConfig.url ? [{ term: 'URL:', value: httpConfig.url, mono: true }] : []),
    { term: 'Method:', value: httpConfig.method ?? 'POST', mono: true },
    ...(httpConfig.timeout ? [{ term: 'Timeout:', value: httpConfig.timeout, mono: true }] : []),
    ...(httpConfig.authInject ? [{ term: 'Auth Inject:', value: httpConfig.authInject, mono: true }] : []),
  ] : []

  const mcpItems = mcpConfig ? [
    { term: 'Path:', value: mcpConfig.path ?? '/mcp', mono: true },
    ...(tool.status?.endpoint ? [{ term: 'Endpoint:', value: tool.status.endpoint, mono: true }] : []),
    ...(mcpConfig.substrateActor?.templateRef ? [{ term: 'Template:', value: ref(mcpConfig.substrateActor.templateRef), mono: true }] : []),
    ...(mcpConfig.substrateActor?.poolRef ? [{ term: 'Pool:', value: ref(mcpConfig.substrateActor.poolRef), mono: true }] : []),
    ...(actor?.actorID ? [{ term: 'Actor ID:', value: actor.actorID, mono: true }] : []),
    ...(actor?.routeHost ? [{ term: 'Route Host:', value: actor.routeHost, mono: true }] : []),
    ...(actor?.poolRef ? [{ term: 'Assigned Pool:', value: ref(actor.poolRef), mono: true }] : []),
  ] : []

  const status = !isBuiltin ? tool.status : undefined
  const statusItems = status ? [
    { term: 'Available:', value: status.available ? 'Yes' : 'No' },
    ...(status.lastCheck ? [{ term: 'Last Check:', value: new Date(status.lastCheck).toLocaleString(), mono: true }] : []),
    ...(status.error ? [{ term: 'Error:', value: <span className="text-status-failed">{status.error}</span> }] : []),
  ] : []

  const title = isBuiltin ? (tool as Record<string, unknown>).name as string : tool.metadata?.name ?? toolName

  return (
    <Page>
      <PageHeader
        mono
        title={title}
        breadcrumb={
          <>
            <Link to="/tools" aria-label="Back to tools" className="font-medium hover:text-foreground">Tools</Link>
            <span aria-hidden="true">/</span>
            <span>Detail</span>
          </>
        }
        meta={
          <>
            {status && (
              <span className={cn('label-mono inline-flex items-center gap-1.5 whitespace-nowrap', status.available ? 'text-status-succeeded' : 'text-status-failed')}>
                <span aria-hidden="true" className="h-[7px] w-[7px] rounded-full bg-current" />
                {status.available ? 'Available' : 'Unavailable'}
              </span>
            )}
            <Tag>{isBuiltin ? 'Built-in' : 'Custom'}</Tag>
            {!isBuiltin && tool.metadata?.namespace && <span>{tool.metadata.namespace}</span>}
          </>
        }
      />

      <p className="-mt-2 max-w-[70ch] text-[17px] leading-normal">
        {isBuiltin ? (tool as Record<string, unknown>).description as string : tool.spec?.description}
      </p>

      {!isBuiltin && tool.spec && (
        <div className="flex flex-wrap items-start gap-x-12 gap-y-9">
          {httpConfig && (
            <Panel title="HTTP Configuration">
              <DefinitionList items={httpItems} />
              {httpConfig.headers && Object.keys(httpConfig.headers).length > 0 && (
                <div className="flex flex-col gap-2">
                  <p className="label-mono text-muted-foreground">Headers:</p>
                  <pre tabIndex={0} role="region" aria-label="HTTP headers" className={codeClassName}>{JSON.stringify(httpConfig.headers, null, 2)}</pre>
                </div>
              )}
            </Panel>
          )}
          {mcpConfig && (
            <Panel title="MCP Actor Configuration"><DefinitionList items={mcpItems} /></Panel>
          )}
          {!httpConfig && !mcpConfig && (
            <Panel title="Configuration">
              <DefinitionList items={[{ term: 'Backend:', value: 'Not configured' }]} />
            </Panel>
          )}
          {status && (
            <Panel title="Status"><DefinitionList items={statusItems} /></Panel>
          )}
        </div>
      )}

      {parameters !== undefined && (
        <Panel title="Parameters (JSON Schema)" caption={rows.length > 0 ? rows.length : undefined} wide>
          {rows.length > 0 && (
            <Table scrollRegionLabel="Parameters">
              <TableHeader>
                <TableRow>
                  <TableHead>Name</TableHead>
                  <TableHead>Type</TableHead>
                  <TableHead>Rule</TableHead>
                  <TableHead>Description</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((row) => (
                  <TableRow key={row.name}>
                    <TableCell className="font-mono font-semibold">{row.name}</TableCell>
                    <TableCell label="Type" className="font-mono text-[13px] text-muted-foreground">{row.type}</TableCell>
                    <TableCell label="Rule" className="text-[13px]">{row.rule}</TableCell>
                    <TableCell label="Description" className="whitespace-normal text-muted-foreground">{row.description}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
          <pre tabIndex={0} role="region" aria-label="Parameters JSON Schema" className={codeClassName}>
            {JSON.stringify(parameters, null, 2)}
          </pre>
        </Panel>
      )}
    </Page>
  )
}
