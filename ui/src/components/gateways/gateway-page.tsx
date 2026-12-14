import { Link } from '@tanstack/react-router'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { EmptyState } from '@/components/ui/empty-state'
import { Skeleton } from '@/components/ui/skeleton'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useGatewayBindings, useGatewayDeliveries, useGatewayEvents, useGatewayLedgerPagination, useGateways } from '@/hooks/use-gateways'
import { GatewayLedgerPagination } from './gateway-pagination'
import { ListAccessError } from '@/components/ui/list-access-error'
import { isGatewayResourceReady, isGatewayStatusFresh } from './gateway-readiness'
import { GatewaySessionQueue } from './gateway-session-queue'
import { GatewayBindingsTable, GatewayDeliveriesTable, GatewayEventsTable, GatewayStatusBadge } from './gateway-tables'
import { cn } from '@/lib/utils'

export function GatewayPage() {
  const eventPage = useGatewayLedgerPagination('all-events')
  const deliveryPage = useGatewayLedgerPagination('all-deliveries')
  const gateways = useGateways()
  const bindings = useGatewayBindings()
  const events = useGatewayEvents({ continue: eventPage.cursor })
  const deliveries = useGatewayDeliveries({ continue: deliveryPage.cursor })

  const eventItems = events.data?.items ?? []
  const deliveryItems = deliveries.data?.items ?? []
  const queued = eventItems.filter((event) => ['Accepted', 'Queued', 'Dispatching'].includes(event.state)).length
  const activeTasks = eventItems.filter((event) => event.state === 'TaskCreated').length
  const pendingDeliveries = deliveryItems.filter((delivery) => ['Pending', 'Sending', 'RetryScheduled'].includes(delivery.state)).length

  return (
    <Page>
      <PageHeader
        eyebrow="External conversation plane"
        title="Gateway switchboard"
        description="Follow normalized messages from durable admission through Session-ordered Tasks to idempotent adapter delivery."
      />

      <SignalRail
        visibleEvents={eventItems.length}
        queuedOnPage={queued}
        tasksOnPage={activeTasks}
        pendingDeliveriesOnPage={pendingDeliveries}
      />

      <Tabs defaultValue="gateways" className="gap-6">
        <div className="overflow-x-auto pb-1">
          <TabsList variant="line" aria-label="Gateway operator views" onFocusCapture={(event) => (event.target as HTMLElement).scrollIntoView?.({ block: 'nearest', inline: 'nearest' })}>
            <TabsTrigger value="gateways">Gateways</TabsTrigger>
            <TabsTrigger value="bindings">Bindings</TabsTrigger>
            <TabsTrigger value="queues">Session queues</TabsTrigger>
            <TabsTrigger value="events">Event ledger</TabsTrigger>
            <TabsTrigger value="deliveries">Delivery outbox</TabsTrigger>
          </TabsList>
        </div>
        <TabsContent value="gateways">
          {gateways.error ? (
            <ListAccessError resource="Gateways" error={gateways.error} />
          ) : gateways.isLoading ? (
            <div className="grid gap-4 md:grid-cols-2">
              {Array.from({ length: 2 }).map((_, index) => <Skeleton key={index} className="h-52 rounded-[10px]" />)}
            </div>
          ) : (gateways.data?.items ?? []).length === 0 ? (
            <EmptyState headline="No Gateways are configured in this namespace." />
          ) : (
            <div className="grid gap-4 md:grid-cols-2">
              {(gateways.data?.items ?? []).map((gateway) => {
                const observed = gateway.status?.observedCapabilities
                const capabilities = observed?.capabilities
                const ready = isGatewayResourceReady(gateway)
                const statusFresh = isGatewayStatusFresh(gateway)
                const note = !statusFresh
                  ? `Status generation ${gateway.status?.observedGeneration ?? 'unobserved'} is stale for generation ${gateway.metadata.generation ?? 'unknown'}.`
                  : gateway.status?.message && !ready ? gateway.status.message : null
                const enabled = [
                  capabilities?.inboundText && 'inbound text',
                  capabilities?.outboundText && 'outbound text',
                  capabilities?.threads && 'threads',
                  capabilities?.senderIdentity && 'sender identity',
                  capabilities?.idempotentDelivery && 'idempotent delivery',
                ].filter((label): label is string => !!label)
                return (
                  <article
                    key={gateway.metadata.name}
                    className={cn(
                      'flex min-w-0 flex-col gap-4 rounded-[10px] bg-background p-5',
                      ready ? 'border border-border' : 'border-[1.5px] border-destructive',
                    )}
                  >
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="flex min-w-0 flex-col gap-1.5">
                        <Link
                          to="/gateways/$gatewayId"
                          params={{ gatewayId: gateway.metadata.name }}
                          className="font-mono text-lg leading-tight font-bold [overflow-wrap:anywhere] hover:underline"
                        >
                          {gateway.metadata.name}
                        </Link>
                        <span className="w-fit rounded-sm border border-border px-2 py-0.5 font-mono text-xs font-medium">{gateway.spec.gatewayClassName}</span>
                      </div>
                      <GatewayStatusBadge state={ready ? 'Ready' : 'NotReady'} />
                    </div>
                    <dl className="grid grid-cols-[minmax(0,auto)_minmax(0,1fr)] gap-x-4 gap-y-2 text-sm">
                      <dt className="label-mono text-muted-foreground">Endpoint</dt>
                      <dd className="min-w-0 font-mono text-[13px] font-medium [overflow-wrap:anywhere]">{gateway.status?.resolvedEndpoint || 'Endpoint unresolved'}</dd>
                      <dt className="label-mono text-muted-foreground">Adapter</dt>
                      <dd className="min-w-0 font-mono text-[13px] font-medium [overflow-wrap:anywhere]">
                        {observed?.adapterName || 'Adapter not observed'}
                        {observed?.adapterVersion && <span className="ml-2 text-muted-foreground">{observed.adapterVersion}</span>}
                      </dd>
                    </dl>
                    {enabled.length > 0 && (
                      <div className="flex flex-wrap gap-1.5">
                        {enabled.map((label) => (
                          <span key={label} className="whitespace-nowrap rounded-sm border border-border px-2 py-0.5 font-mono text-xs font-medium">{label}</span>
                        ))}
                      </div>
                    )}
                    {note && (
                      <p className="rounded-md bg-well px-3 py-2 text-sm text-destructive [overflow-wrap:anywhere]">{note}</p>
                    )}
                  </article>
                )
              })}
            </div>
          )}
        </TabsContent>
        <TabsContent value="bindings">
          {bindings.error
            ? <ListAccessError resource="GatewayBindings" error={bindings.error} />
            : <GatewayBindingsTable bindings={bindings.data?.items ?? []} loading={bindings.isLoading} />}
        </TabsContent>
        <TabsContent value="queues" className="flex flex-col gap-3">
          {events.error ? (
            <ListAccessError resource="gateway Session queues" error={events.error} />
          ) : (
            <>
              <GatewaySessionQueue events={eventItems} loading={events.isLoading} />
              <GatewayLedgerPagination
                label="queue event records"
                page={eventPage.page}
                hasPrevious={eventPage.hasPrevious}
                nextCursor={events.data?.metadata?.continue}
                onPrevious={eventPage.previous}
                onNext={eventPage.next}
              />
            </>
          )}
        </TabsContent>
        <TabsContent value="events" className="flex flex-col gap-3">
          {events.error ? (
            <ListAccessError resource="gateway events" error={events.error} />
          ) : (
            <>
              <GatewayEventsTable events={eventItems} loading={events.isLoading} />
              <GatewayLedgerPagination
                label="events"
                page={eventPage.page}
                hasPrevious={eventPage.hasPrevious}
                nextCursor={events.data?.metadata?.continue}
                onPrevious={eventPage.previous}
                onNext={eventPage.next}
              />
            </>
          )}
        </TabsContent>
        <TabsContent value="deliveries" className="flex flex-col gap-3">
          {deliveries.error ? (
            <ListAccessError resource="gateway deliveries" error={deliveries.error} />
          ) : (
            <>
              <GatewayDeliveriesTable deliveries={deliveryItems} loading={deliveries.isLoading} />
              <GatewayLedgerPagination
                label="deliveries"
                page={deliveryPage.page}
                hasPrevious={deliveryPage.hasPrevious}
                nextCursor={deliveries.data?.metadata?.continue}
                onPrevious={deliveryPage.previous}
                onNext={deliveryPage.next}
              />
            </>
          )}
        </TabsContent>
      </Tabs>
    </Page>
  )
}

function SignalRail({ visibleEvents, queuedOnPage, tasksOnPage, pendingDeliveriesOnPage }: {
  visibleEvents: number
  queuedOnPage: number
  tasksOnPage: number
  pendingDeliveriesOnPage: number
}) {
  const stages = [
    { label: 'Ingress records loaded', value: visibleEvents, note: 'event page' },
    { label: 'Queue records loaded', value: queuedOnPage, note: 'event page' },
    { label: 'Task records loaded', value: tasksOnPage, note: 'event page' },
    { label: 'Pending deliveries loaded', value: pendingDeliveriesOnPage, note: 'delivery page' },
  ]
  return (
    <section className="flex flex-col gap-2">
      <StatStrip>
        {stages.map(({ label, value, note }, index) => (
          <Stat
            key={label}
            className="flex-[1_1_170px]"
            value={value}
            label={`${String(index + 1).padStart(2, '0')} · ${note}`}
            note={label}
            tone={index === stages.length - 1 && value > 0 ? 'pending' : 'default'}
          />
        ))}
      </StatStrip>
      <p className="text-[13px] text-muted-foreground">
        <span className="font-medium text-foreground">Current ledger page sample</span>
        {' · '}
        Each value reflects only its loaded page (up to 100 records), not namespace totals.
      </p>
    </section>
  )
}
