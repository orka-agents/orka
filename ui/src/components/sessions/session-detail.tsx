import { useAppNavigate } from '@/hooks/use-app-navigate'
import { useState } from 'react'
import { Link, useSearch } from '@tanstack/react-router'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { StatStrip, Stat } from '@/components/ui/stat-strip'
import { SectionHeader } from '@/components/ui/section-header'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { Activity, ArrowLeft, MessageSquare, SearchX, ShieldCheck, Trash2, type LucideIcon } from 'lucide-react'
import { TranscriptViewer } from './transcript-viewer'
import { SessionEventTimeline } from './session-event-timeline'
import { SessionExecutionRouteLedger } from '@/components/execution/execution-route-ledger'
import { useSession, useDeleteSession } from '@/hooks/use-sessions'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { isChatSession } from '@/lib/transcript'
import { toast } from 'sonner'

const SESSION_TABS = new Set(['overview', 'timeline'])

function SessionUnavailable({ title, icon, headline, hint, alert = false }: {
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
              <Link to="/sessions"><ArrowLeft className="h-4 w-4" /> Back to sessions</Link>
            </Button>
          }
        />
      </div>
    </Page>
  )
}

export function SessionDetail({ sessionId }: { sessionId: string }) {
  const { data: session, isLoading, error } = useSession(sessionId)
  const deleteSession = useDeleteSession()
  const navigate = useAppNavigate()
  const search = useSearch({ from: '/sessions/$sessionId' })
  const [tabState, setTabState] = useState<{ override: string | null; seen?: string }>({ override: null })
  if (tabState.seen !== search.tab) setTabState({ override: null, seen: search.tab })
  const requestedTab = tabState.override ?? search.tab ?? 'overview'
  const activeTab = SESSION_TABS.has(requestedTab) ? requestedTab : 'overview'
  const setTab = (tab: string) => {
    setTabState({ override: tab, seen: search.tab })
    void navigate({ to: '/sessions/$sessionId', params: { sessionId }, search: { tab }, replace: true })
  }

  const handleDelete = async (name: string) => {
    if (deleteSession.isPending || !confirm(`Delete session "${name}"?`)) return
    try {
      await deleteSession.mutateAsync(name)
      toast.success('Session deleted')
      void navigate({ to: '/sessions' })
    } catch (err) {
      toast.error(`Failed to delete session: ${err instanceof Error ? err.message : 'Unknown error'}`)
    }
  }

  if (isLoading) {
    return (
      <Page>
        <Skeleton className="h-8 w-64" />
        <Skeleton className="h-64 w-full" />
      </Page>
    )
  }

  const missing = isNotFoundError(error)
  const forbidden = isForbiddenError(error)
  if (forbidden || (error && !missing && !session)) {
    const message = error instanceof Error ? error.message : ''
    return (
      <SessionUnavailable
        alert
        title="Could not load session"
        icon={forbidden ? ShieldCheck : Activity}
        headline={forbidden ? 'Not authorized to view sessions' : `Session "${sessionId}" failed to load`}
        hint={forbidden
          ? `Your token lacks sessions read permission${message ? ` (${message})` : ''}.`
          : message || 'The session request failed.'}
      />
    )
  }

  if (missing || !session) {
    return (
      <SessionUnavailable
        title="Session not found"
        icon={SearchX}
        headline={`No session named "${sessionId}"`}
        hint="It may have been deleted, or it belongs to another namespace."
      />
    )
  }

  return (
    <Page>
      <PageHeader
        mono
        title={session.name}
        breadcrumb={
          <>
            <Link to="/sessions" aria-label="Back to sessions" className="font-medium hover:text-foreground">Sessions</Link>
            <span aria-hidden="true">/</span>
            <span>Detail</span>
          </>
        }
        meta={<span>{session.namespace}</span>}
        action={
          <div className="flex items-center gap-2">
            {isChatSession(session.name) && !session.executionControl && (
              <Button asChild variant="outline" size="sm">
                <Link to="/chat" search={{ session: session.name }}><MessageSquare className="mr-2 h-4 w-4" /> Continue chat</Link>
              </Button>
            )}
            <Button
              variant="destructive"
              size="sm"
              onClick={() => handleDelete(session.name)}
              aria-disabled={deleteSession.isPending || undefined}
              className="aria-disabled:opacity-50"
            >
              <Trash2 className="mr-2 h-4 w-4" /> {deleteSession.isPending ? 'Deleting...' : 'Delete'}
            </Button>
          </div>
        }
      />

      <SessionExecutionRouteLedger session={session} />

      <Tabs value={activeTab} onValueChange={setTab}>
        <TabsList>
          <TabsTrigger value="overview">Overview</TabsTrigger>
          <TabsTrigger value="timeline">Timeline</TabsTrigger>
        </TabsList>

        <TabsContent value="overview" className="flex flex-col gap-8">
          <StatStrip>
            <Stat value={session.messageCount ?? '0'} label="Messages" />
            <Stat value={session.inputTokens ?? '0'} label="Input tokens" />
            <Stat value={session.outputTokens ?? '0'} label="Output tokens" />
            <div data-slot="stat" className="flex min-w-0 flex-[2_1_240px] flex-col gap-2 border-l border-border px-5 py-[18px]">
              <span className="label-mono text-muted-foreground">Active task</span>
              <span className="font-mono text-sm font-semibold [overflow-wrap:anywhere]">{session.activeTask || '-'}</span>
            </div>
          </StatStrip>

          <section className="flex min-w-0 flex-col gap-3.5">
            <SectionHeader title="Transcript" />
            <TranscriptViewer transcript={session.transcript} />
          </section>
        </TabsContent>

        <TabsContent value="timeline">
          <SessionEventTimeline key={`${session.namespace}/${session.name}`} sessionId={session.name} />
        </TabsContent>
      </Tabs>
    </Page>
  )
}
