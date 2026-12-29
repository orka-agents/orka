import { Link } from '@tanstack/react-router'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Badge } from '@/components/ui/badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { SectionHeader } from '@/components/ui/section-header'
import { Stat, StatStrip } from '@/components/ui/stat-strip'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { useToolListAll } from '@/hooks/use-tools'

type ToolItem = NonNullable<ReturnType<typeof useToolListAll>['data']>['items'][number]

function ToolTable({ title, tools }: { title: string; tools: ToolItem[] }) {
  if (tools.length === 0) return null
  return (
    <section className="flex flex-col">
      <SectionHeader title={title} count={tools.length} />
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Name</TableHead>
            <TableHead>Namespace</TableHead>
            <TableHead>What it does</TableHead>
            <TableHead>Status</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {tools.map((tool) => (
            <TableRow key={tool.name}>
              <TableCell>
                <Link to="/tools/$toolName" params={{ toolName: tool.name }} className="font-mono text-sm font-semibold hover:underline">
                  {tool.name}
                </Link>
              </TableCell>
              <TableCell label="Namespace" className="font-mono text-[13px] text-muted-foreground">{tool.namespace ?? '-'}</TableCell>
              <TableCell
                label="What it does"
                className="max-w-48 truncate text-muted-foreground xl:max-w-xs"
                title={tool.description}
              >
                {tool.description}
              </TableCell>
              <TableCell label="Status">
                {tool.builtin ? (
                  <span className="text-muted-foreground" title="Built-in tools have no availability check">—</span>
                ) : tool.available ? (
                  <Badge className="text-status-succeeded" variant="secondary">Available</Badge>
                ) : (
                  <Badge className="text-status-failed" variant="secondary">Unavailable</Badge>
                )}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </section>
  )
}

export function ToolList() {
  const { data, isLoading, error } = useToolListAll()
  const tools = data?.items ?? []
  const custom = tools.filter((tool) => !tool.builtin)
  const builtIn = tools.filter((tool) => tool.builtin)

  return (
    <Page>
      <PageHeader title="Tools" description="What agents are allowed to call. Built-in tools ship with Orka; custom tools belong to a namespace." />
      {error ? (
        <ListAccessError error={error} resource="tools" />
      ) : isLoading ? (
        <div className="flex flex-col">
          <div className="border-b-2 border-foreground pb-2.5"><Skeleton className="h-[22px] w-40" /></div>
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Namespace</TableHead>
                <TableHead>What it does</TableHead>
                <TableHead>Status</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {Array.from({ length: 5 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: 4 }).map((_, j) => (
                    <TableCell key={j}><Skeleton className="h-4 w-20" /></TableCell>
                  ))}
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      ) : tools.length === 0 ? (
        <EmptyState headline="No tools found." />
      ) : (
        <>
          <StatStrip>
            <Stat value={tools.length} label="Tools" />
            <Stat value={custom.length} label="Custom" />
            <Stat value={builtIn.length} label="Built-in" />
          </StatStrip>
          <ToolTable title="Custom" tools={custom} />
          <ToolTable title="Built-in" tools={builtIn} />
        </>
      )}
    </Page>
  )
}
