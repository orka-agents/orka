import { ArrowLeft } from 'lucide-react'
import { Link } from '@tanstack/react-router'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { DefinitionList } from '@/components/ui/definition-list'
import { SectionHeader } from '@/components/ui/section-header'
import { Skeleton } from '@/components/ui/skeleton'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useGateway, useGatewayBindings, useGatewayDeliveries, useGatewayEvents, useGatewayLedgerPagination } from '@/hooks/use-gateways'
import { GatewayLedgerPagination } from './gateway-pagination'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Button } from '@/components/ui/button'
import { AccessErrorView, NotFoundView } from '@/components/common/not-found-page'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { isGatewayResourceReady, isGatewayStatusFresh } from './gateway-readiness'
import { GatewaySessionQueue } from './gateway-session-queue'
import { GatewayBindingsTable, GatewayDeliveriesTable, GatewayEventsTable, GatewayStatusBadge } from './gateway-tables'
import { formatTimestamp } from '@/lib/time'
import { humanizeCamelCase } from '@/lib/utils'

export function GatewayDetail({ name }: { name: string }) {
  const eventPage = useGatewayLedgerPagination(`${name}:events`)
  const deliveryPage = useGatewayLedgerPagination(`${name}:deliveries`)
  const gateway = useGateway(name)
  const bindings = useGatewayBindings(name)
  const events = useGatewayEvents({ gateway: name, continue: eventPage.cursor })
  const deliveries = useGatewayDeliveries({ gateway: name, continue: deliveryPage.cursor })

  if (gateway.isLoading) return <Page><Skeleton className="h-8 w-64" /><Skeleton className="h-96 w-full" /></Page>
  const backToGateways = <Button asChild variant="outline"><Link to="/gateways"><ArrowLeft className="mr-1 h-4 w-4" />Back to Gateways</Link></Button>
  if (gateway.error && !isNotFoundError(gateway.error) && (isForbiddenError(gateway.error) || !gateway.data)) {
    return <AccessErrorView title="Could not load Gateway" resource={`Gateway ${name}`} error={gateway.error} action={backToGateways} />
  }
  if (isNotFoundError(gateway.error) || !gateway.data) {
    return (
      <NotFoundView
        title="Gateway not found"
        headline={`No Gateway named "${name}"`}
        hint="It may have been deleted, or it belongs to another namespace."
        action={backToGateways}
      />
    )
  }

  const item = gateway.data
  const observed = item.status?.observedCapabilities
  const capabilities = observed?.capabilities
  const ready = isGatewayResourceReady(item)
  const statusFresh = isGatewayStatusFresh(item)
  const enabledCapabilities = Object.entries(capabilities ?? {}).filter(([, enabled]) => enabled)
  return (
    <Page>
      <PageHeader
        mono
        eyebrow={item.spec.gatewayClassName}
        title={item.metadata.name}
        description="Adapter readiness, semantic bindings, Session queue, and delivery history."
        breadcrumb={<Link to="/gateways" className="font-medium hover:text-foreground">Back to switchboard</Link>}
        meta={<GatewayStatusBadge state={ready ? 'Ready' : 'NotReady'} />}
      />

      <div className="flex flex-wrap items-start gap-x-12 gap-y-9">
        <section className="flex min-w-[min(100%,260px)] flex-[1.25_1_320px] flex-col gap-3.5">
          <SectionHeader title="Adapter boundary" />
          <div className="rounded-md bg-well px-3 py-2.5 font-mono text-[13px] font-medium [overflow-wrap:anywhere]">{item.status?.resolvedEndpoint || 'Unresolved endpoint'}</div>
          {!statusFresh && (
            <p className="rounded-md border border-destructive px-3 py-2 text-sm text-destructive">
              Status generation {item.status?.observedGeneration ?? 'unobserved'} is stale for generation {item.metadata.generation ?? 'unknown'}; adapter details may describe the previous spec.
            </p>
          )}
          <DefinitionList
            items={[
              { term: 'Adapter', value: observed?.adapterName || 'Not observed', mono: true },
              { term: 'Version', value: observed?.adapterVersion || '—', mono: true },
              { term: 'Contract', value: observed?.contractVersion || '—', mono: true },
              { term: 'Last probe', value: formatTimestamp(item.status?.lastSuccessfulProbe), mono: true },
            ]}
          />
          {item.status?.message && <p className="text-sm text-muted-foreground">{item.status.message}</p>}
        </section>
        <section className="flex min-w-[min(100%,260px)] flex-[0.75_1_240px] flex-col gap-3.5">
          <SectionHeader title="Observed capabilities" />
          <div className="flex flex-wrap gap-1.5">
            {enabledCapabilities.map(([name]) => (
              <span key={name} className="whitespace-nowrap rounded-sm border border-border px-2 py-0.5 font-mono text-xs font-medium">{humanizeCamelCase(name)}</span>
            ))}
            {!capabilities && <p className="text-sm text-muted-foreground">Capabilities have not been observed.</p>}
          </div>
        </section>
      </div>

      <Tabs defaultValue="events" className="gap-6">
        <div className="overflow-x-auto pb-1">
          <TabsList variant="line" onFocusCapture={(event) => (event.target as HTMLElement).scrollIntoView?.({ block: 'nearest', inline: 'nearest' })}>
            <TabsTrigger value="queues">Session queues</TabsTrigger>
            <TabsTrigger value="events">Event timeline</TabsTrigger>
            <TabsTrigger value="deliveries">Deliveries</TabsTrigger>
            <TabsTrigger value="bindings">Bindings</TabsTrigger>
          </TabsList>
        </div>
        <TabsContent value="queues" className="flex flex-col gap-3">
          {events.error ? <ListAccessError resource="gateway Session queues" error={events.error} /> : <>
            <GatewaySessionQueue events={events.data?.items ?? []} loading={events.isLoading} />
            <GatewayLedgerPagination
              label="queue event records"
              page={eventPage.page}
              hasPrevious={eventPage.hasPrevious}
              nextCursor={events.data?.metadata?.continue}
              onPrevious={eventPage.previous}
              onNext={eventPage.next}
            />
          </>}
        </TabsContent>
        <TabsContent value="events" className="flex flex-col gap-3">
          {events.error ? <ListAccessError resource="gateway events" error={events.error} /> : <>
            <GatewayEventsTable events={events.data?.items ?? []} loading={events.isLoading} />
            <GatewayLedgerPagination
              label="events"
              page={eventPage.page}
              hasPrevious={eventPage.hasPrevious}
              nextCursor={events.data?.metadata?.continue}
              onPrevious={eventPage.previous}
              onNext={eventPage.next}
            />
          </>}
        </TabsContent>
        <TabsContent value="deliveries" className="flex flex-col gap-3">
          {deliveries.error ? <ListAccessError resource="gateway deliveries" error={deliveries.error} /> : <>
            <GatewayDeliveriesTable deliveries={deliveries.data?.items ?? []} loading={deliveries.isLoading} />
            <GatewayLedgerPagination
              label="deliveries"
              page={deliveryPage.page}
              hasPrevious={deliveryPage.hasPrevious}
              nextCursor={deliveries.data?.metadata?.continue}
              onPrevious={deliveryPage.previous}
              onNext={deliveryPage.next}
            />
          </>}
        </TabsContent>
        <TabsContent value="bindings">
          {bindings.error
            ? <ListAccessError resource="GatewayBindings" error={bindings.error} />
            : <GatewayBindingsTable bindings={bindings.data?.items ?? []} loading={bindings.isLoading} />}
        </TabsContent>
      </Tabs>
    </Page>
  )
}
