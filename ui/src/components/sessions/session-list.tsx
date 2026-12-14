import { useRef, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { Badge } from '@/components/ui/badge'
import { EmptyState } from '@/components/ui/empty-state'
import { SectionHeader } from '@/components/ui/section-header'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { Page } from '@/components/layout/page'
import { ListAccessError } from '@/components/ui/list-access-error'
import { PageHeader } from '@/components/layout/page-header'
import { Trash2 } from 'lucide-react'
import { useSessionListPages, useDeleteSession } from '@/hooks/use-sessions'
import { timeAgo } from '@/lib/time'
import { toast } from 'sonner'

export function SessionList() {
  const { data, isLoading, error, fetchNextPage, hasNextPage, isFetchingNextPage } = useSessionListPages()
  const deleteSession = useDeleteSession()
  const sessions = error ? [] : (data?.pages ?? []).flatMap((page) => page.items)
  const running = sessions.filter((session) => session.activeTask).length
  const messages = sessions.reduce((sum, session) => sum + Number(session.messageCount ?? 0), 0)
  const inputTokens = sessions.reduce((sum, session) => sum + Number(session.inputTokens ?? 0), 0)
  const outputTokens = sessions.reduce((sum, session) => sum + Number(session.outputTokens ?? 0), 0)

  const [pendingDeletes, setPendingDeletes] = useState<ReadonlySet<string>>(() => new Set())
  const pendingRef = useRef(new Set<string>())
  const deletePending = (name: string) => pendingDeletes.has(name)
  const handleDelete = async (name: string) => {
    if (pendingRef.current.has(name) || !confirm(`Delete session "${name}"?`)) return
    pendingRef.current.add(name)
    setPendingDeletes(new Set(pendingRef.current))
    try {
      await deleteSession.mutateAsync(name)
      toast.success('Session deleted')
    } catch (err) {
      toast.error(`Failed to delete session: ${err instanceof Error ? err.message : 'Unknown error'}`)
    } finally {
      pendingRef.current.delete(name)
      setPendingDeletes(new Set(pendingRef.current))
    }
  }

  const heads = (
    <TableHeader>
      <TableRow>
        <TableHead>Session</TableHead>
        <TableHead>Namespace</TableHead>
        <TableHead>Messages</TableHead>
        <TableHead>Tokens</TableHead>
        <TableHead>Active task</TableHead>
        <TableHead>Age</TableHead>
        <TableHead className="w-12"><span className="sr-only">Actions</span></TableHead>
      </TableRow>
    </TableHeader>
  )

  return (
    <Page>
      <PageHeader title="Sessions" description="Conversations that keep their history between tasks, from chat, gateways and pull requests." />
      {isLoading ? (
        <div className="flex flex-col">
          <div className="border-b-2 border-foreground pb-2.5"><Skeleton className="h-[22px] w-40" /></div>
          <Table>
            {heads}
            <TableBody>
              {Array.from({ length: 5 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: 7 }).map((_, j) => (
                    <TableCell key={j}><Skeleton className="h-4 w-20" /></TableCell>
                  ))}
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      ) : error ? (
        <ListAccessError error={error} resource="sessions" />
      ) : sessions.length === 0 ? (
        <EmptyState headline="No sessions found." />
      ) : (
        <>
          <StatStrip>
            <Stat value={sessions.length} label="Sessions" />
            <Stat value={running} label="With a task running" tone={running > 0 ? 'running' : 'default'} />
            <Stat value={messages.toLocaleString()} label="Messages" />
            <Stat
              value={(inputTokens + outputTokens).toLocaleString()}
              label="Tokens"
              note={`${inputTokens.toLocaleString()} in · ${outputTokens.toLocaleString()} out`}
            />
          </StatStrip>
          <section className="flex flex-col">
            <SectionHeader title="All sessions" count={sessions.length} />
            <Table>
              {heads}
              <TableBody>
                {sessions.map((session) => (
                  <TableRow key={session.name}>
                    <TableCell>
                      <Link to="/sessions/$sessionId" params={{ sessionId: session.name }} className="font-mono text-sm font-semibold hover:underline">
                        {session.name}
                      </Link>
                    </TableCell>
                    <TableCell label="Namespace" className="font-mono text-[13px] text-muted-foreground">{session.namespace}</TableCell>
                    <TableCell label="Messages" className="font-mono">{session.messageCount ?? '0'}</TableCell>
                    <TableCell label="Tokens" className="font-mono text-[13px]">{session.inputTokens ?? '0'} / {session.outputTokens ?? '0'}</TableCell>
                    <TableCell label="Active task">
                      {session.activeTask ? (
                        <Badge variant="secondary">{session.activeTask}</Badge>
                      ) : '-'}
                    </TableCell>
                    <TableCell label="Age" className="font-mono text-[13px] text-muted-foreground">{timeAgo(session.createdAt, { compact: true })}</TableCell>
                    <TableCell>
                      <Button
                        variant="ghost"
                        size="icon"
                        aria-label={`Delete session ${session.name}`}
                        title="Delete session"
                        onClick={() => handleDelete(session.name)}
                        aria-disabled={deletePending(session.name) || undefined}
                        className="aria-disabled:opacity-50"
                      >
                        <Trash2 className="h-4 w-4 text-muted-foreground" />
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </section>
        </>
      )}
      {hasNextPage && (
        <div className="flex justify-center">
          <Button variant="outline" onClick={() => fetchNextPage()} disabled={isFetchingNextPage}>
            {isFetchingNextPage ? 'Loading…' : 'Load more'}
          </Button>
        </div>
      )}
    </Page>
  )
}
