import { Link } from '@tanstack/react-router'
import { ArrowLeft } from 'lucide-react'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { Badge } from '@/components/ui/badge'
import { DefinitionList } from '@/components/ui/definition-list'
import { SectionHeader } from '@/components/ui/section-header'
import { Skeleton } from '@/components/ui/skeleton'
import { useGatewayBinding } from '@/hooks/use-gateways'
import { Button } from '@/components/ui/button'
import { AccessErrorView, NotFoundView } from '@/components/common/not-found-page'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { isGatewayResourceReady, isGatewayStatusFresh } from './gateway-readiness'
import { GatewayStatusBadge } from './gateway-tables'
import { formatTimestamp } from '@/lib/time'
import { cn, humanizeCamelCase } from '@/lib/utils'

function Panel({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="flex min-w-[min(100%,260px)] flex-1 flex-col gap-3.5">
      <SectionHeader title={title} />
      {children}
    </section>
  )
}

function Tag({ children }: { children: React.ReactNode }) {
  return <span className="whitespace-nowrap rounded-sm border border-border px-2 py-0.5 font-mono text-xs font-medium">{children}</span>
}

export function GatewayBindingDetail({ name }: { name: string }) {
  const binding = useGatewayBinding(name)

  if (binding.isLoading) return <Page><Skeleton className="h-8 w-64" /><Skeleton className="h-96 w-full" /></Page>
  const backToGateways = <Button asChild variant="outline"><Link to="/gateways"><ArrowLeft className="mr-1 h-4 w-4" />Back to Gateways</Link></Button>
  if (binding.error && !isNotFoundError(binding.error) && (isForbiddenError(binding.error) || !binding.data)) {
    return <AccessErrorView title="Could not load GatewayBinding" resource={`GatewayBinding ${name}`} error={binding.error} action={backToGateways} />
  }
  if (isNotFoundError(binding.error) || !binding.data) {
    return (
      <NotFoundView
        title="GatewayBinding not found"
        headline={`No GatewayBinding named "${name}"`}
        hint="It may have been deleted, or it belongs to another namespace."
        action={backToGateways}
      />
    )
  }

  const item = binding.data
  const senderMode = item.spec.senderPolicy?.mode || 'allowlist'
  const allowedSenders = item.spec.senderPolicy?.allowedSenderIds ?? []
  const taskDefaults = item.spec.taskDefaults
  const resolvedCapabilities = item.status?.resolvedCapabilities
  const ready = isGatewayResourceReady(item)
  const statusFresh = isGatewayStatusFresh(item)

  const kv = (term: string, value: string, mono = false) => ({ term, value, mono })

  return (
    <Page>
      <PageHeader
        mono
        eyebrow={`GatewayBinding · priority ${item.spec.priority ?? 0}`}
        title={item.metadata.name}
        description="Inspect the exact external identity boundary, sender authorization, Session routing, and Task defaults programmed by this binding."
        breadcrumb={
          <>
            <Link to="/gateways" className="font-medium hover:text-foreground">Gateways</Link>
            <span aria-hidden="true">/</span>
            <Link
              to="/gateways/$gatewayId"
              params={{ gatewayId: item.spec.gatewayRef.name }}
              className="font-medium hover:text-foreground"
            >
              Back to Gateway {item.spec.gatewayRef.name}
            </Link>
          </>
        }
        meta={<GatewayStatusBadge state={ready ? 'Ready' : 'NotReady'} />}
      />

      <div className="flex flex-wrap items-stretch gap-4 rounded-[10px] border border-border bg-bar p-5">
        <RouteEndpoint
          label="Gateway"
          name={item.spec.gatewayRef.name}
          link={<Link to="/gateways/$gatewayId" params={{ gatewayId: item.spec.gatewayRef.name }} className="hover:underline">{item.spec.gatewayRef.name}</Link>}
        />
        <span className="hidden items-center font-mono text-muted-foreground md:flex" aria-hidden="true">→</span>
        <RouteEndpoint
          label="Agent"
          name={item.spec.agentRef.name}
          link={<Link to="/agents/$agentId" params={{ agentId: item.spec.agentRef.name }} className="hover:underline">{item.spec.agentRef.name}</Link>}
        />
      </div>

      <div className="flex flex-wrap items-start gap-x-12 gap-y-9">
        <Panel title="Exact match boundary">
          <DefinitionList
            items={[
              kv('Account', item.spec.match.accountId, true),
              kv('Context', item.spec.match.contextId, true),
              kv('Thread', item.spec.match.threadId || 'Any thread', !!item.spec.match.threadId),
              kv('Exact sender', item.spec.match.senderId || 'Any authorized sender', !!item.spec.match.senderId),
            ]}
          />
        </Panel>

        <Panel title="Sender authorization">
          <DefinitionList items={[{ term: 'Policy mode', value: <Badge variant={senderMode === 'all' ? 'secondary' : 'outline'}>{senderMode}</Badge> }]} />
          {senderMode === 'all' ? (
            <p className="text-sm text-muted-foreground">Every normalized sender in the matched external context is authorized.</p>
          ) : allowedSenders.length === 0 ? (
            <p className="text-sm text-muted-foreground">No sender IDs are allowlisted; ingress fails closed unless an exact sender match is configured.</p>
          ) : (
            <div className="flex flex-col gap-2">
              <p className="label-mono text-muted-foreground">Allowed sender IDs</p>
              <div className="flex flex-wrap gap-1.5">
                {allowedSenders.map((sender) => <Tag key={sender}>{sender}</Tag>)}
              </div>
            </div>
          )}
        </Panel>

        <Panel title="Session policy">
          <DefinitionList
            items={[
              kv('Derivation mode', item.spec.session?.mode || 'context'),
              kv('Explicit name', item.spec.session?.name || 'Derived at admission', !!item.spec.session?.name),
              kv('Active turn', item.spec.activeTurnBehavior || 'queue'),
              kv('Ordering', 'FIFO per Session'),
            ]}
          />
        </Panel>

        <Panel title="Task defaults">
          <DefinitionList
            items={[
              kv('Task priority', formatOptionalNumber(taskDefaults?.priority)),
              kv('Timeout', taskDefaults?.timeout || 'Controller default', !!taskDefaults?.timeout),
              kv('Max retries', formatOptionalNumber(taskDefaults?.retryPolicy?.maxRetries)),
              kv('Retry multiplier', formatOptionalNumber(taskDefaults?.retryPolicy?.backoffMultiplier)),
              kv('Initial retry delay', taskDefaults?.retryPolicy?.initialDelay || 'Controller default', !!taskDefaults?.retryPolicy?.initialDelay),
              kv('Runtime max turns', formatOptionalNumber(taskDefaults?.agentRuntimeMaxTurns)),
            ]}
          />
        </Panel>

        <Panel title="Readiness gates">
          {!statusFresh && (
            <p className="rounded-md border border-destructive px-3 py-2 text-sm text-destructive">
              Status generation {item.status?.observedGeneration ?? 'unobserved'} is stale for generation {item.metadata.generation ?? 'unknown'}; this binding is not currently routable.
            </p>
          )}
          <div className="grid grid-cols-[repeat(auto-fill,minmax(130px,1fr))] gap-2">
            <ReadinessGate label="Accepted" ready={statusFresh && item.status?.accepted} />
            <ReadinessGate label="References resolved" ready={statusFresh && item.status?.resolvedRefs} />
            <ReadinessGate label="Programmed" ready={statusFresh && item.status?.programmed} />
            <ReadinessGate label="Ready" ready={ready} />
          </div>
          {item.status?.message && <p className="rounded-md bg-well px-3 py-2 text-sm text-muted-foreground">{item.status.message}</p>}
          {(item.status?.conditions?.length ?? 0) > 0 && (
            <div className="flex flex-col gap-2.5">
              <p className="label-mono text-muted-foreground">Controller conditions</p>
              {item.status?.conditions?.map((condition) => (
                <div key={condition.type} className="flex flex-wrap items-center gap-2 border-b border-border pb-2.5 text-sm last:border-0">
                  <Badge variant={condition.status === 'True' ? 'outline' : 'secondary'}>{condition.type}</Badge>
                  <span className="font-mono text-[13px]">{condition.status}</span>
                  {condition.reason && <span className="text-muted-foreground">· {condition.reason}</span>}
                  {condition.message && <span className="basis-full text-xs text-muted-foreground">{condition.message}</span>}
                </div>
              ))}
            </div>
          )}
        </Panel>

        <Panel title="Activity and capabilities">
          <DefinitionList
            items={[
              kv('Last inbound', formatTimestamp(item.status?.lastInboundActivity), true),
              kv('Last outbound', formatTimestamp(item.status?.lastOutboundActivity), true),
              kv('Observed generation', item.status?.observedGeneration?.toString() || 'Not observed', true),
              kv('Created', formatTimestamp(item.metadata.creationTimestamp), true),
            ]}
          />
          <div className="flex flex-col gap-2">
            <p className="label-mono text-muted-foreground">Resolved adapter capabilities</p>
            <div className="flex flex-wrap gap-1.5">
              {Object.entries(resolvedCapabilities ?? {}).filter(([, enabled]) => enabled).map(([capability]) => (
                <Tag key={capability}>{humanizeCamelCase(capability)}</Tag>
              ))}
              {!resolvedCapabilities && <span className="text-sm text-muted-foreground">No capabilities have been resolved.</span>}
            </div>
          </div>
        </Panel>
      </div>
    </Page>
  )
}

function RouteEndpoint({ label, name, link }: { label: string; name: string; link: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-1 basis-[200px] flex-col gap-1">
      <p className="label-mono text-muted-foreground">{label}</p>
      <p className="truncate font-mono text-base font-bold" title={name}>{link}</p>
    </div>
  )
}

function ReadinessGate({ label, ready }: { label: string; ready?: boolean }) {
  return (
    <div
      className={cn(
        'flex flex-col gap-1 rounded-md border border-border border-l-[3px] bg-background px-3 py-2 text-sm',
        ready ? 'border-l-status-succeeded' : 'border-l-border',
      )}
    >
      <span>{label}</span>
      <GatewayStatusBadge state={ready ? 'Ready' : 'NotReady'} />
    </div>
  )
}

function formatOptionalNumber(value?: number) {
  return value === undefined ? 'Controller default' : value.toString()
}
