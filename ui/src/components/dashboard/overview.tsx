import { Link } from '@tanstack/react-router'
import { useTaskListAll } from '@/hooks/use-tasks'
import { useAttention } from '@/hooks/use-attention'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { SectionHeader } from '@/components/ui/section-header'
import { Distribution } from '@/components/ui/distribution'
import { taskPhaseSchema } from '@/schemas/task'
import { HomeHero } from './home-hero'
import { RecentTasks } from './recent-tasks'
import { NeedsYouCard } from './needs-you-card'
import { RightNow } from './right-now'
import { loadProblem, loadProblemText } from '@/lib/load-problem'

const PHASES = taskPhaseSchema.options

export function Overview() {
  const { data: tasksData, isLoading: tasksLoading, error: tasksError } = useTaskListAll('100', 60000)
  const { data: attention, isLoading: attentionLoading } = useAttention(5, 30000)

  const tasksProblem = loadProblem(tasksError, tasksData !== undefined)

  const tasks = tasksData?.items ?? []
  const tasksTruncated = tasksData?.truncated ?? Boolean(tasksData?.metadata?.continue)
  const distribution = PHASES.map((phase) => ({
    phase,
    count: tasks.filter((t) => (t.status?.phase ?? 'Pending') === phase).length,
  })).filter((seg) => seg.count > 0)

  return (
    <Page>
      <PageHeader title="Home" description="Overview of your Orka workspace" action={<Link to="/usage" className="text-sm text-primary underline">Usage and PR outcomes</Link>} />
      {tasksTruncated && !tasksProblem && (
        <p className="text-sm text-muted-foreground" role="status">
          Task counts and phase distribution use {tasks.length.toLocaleString()} loaded tasks in resource-key order. More tasks exist.
        </p>
      )}
      <HomeHero
        attention={attention}
        attentionLoading={attentionLoading}
        tasks={tasksData?.items}
        tasksTruncated={tasksTruncated}
        tasksProblem={tasksProblem}
        tasksLoading={tasksLoading}
      />
      <NeedsYouCard />
      {!tasksProblem && <RightNow tasks={tasksData?.items} />}
      <section aria-label="All tasks" id="all-tasks" className="flex min-w-0 flex-col gap-4">
        <SectionHeader title={tasksLoading || tasksProblem ? 'All tasks' : `All ${tasks.length.toLocaleString()}${tasksTruncated ? '+' : ''} tasks`} />
        <div className="flex flex-col gap-3">
          <h3 className="label-mono text-muted-foreground">
            {tasksTruncated ? 'Loaded Phase Distribution' : 'Phase Distribution'}
          </h3>
          {tasksProblem ? (
            <p className="text-sm text-muted-foreground" role="alert">
              {loadProblemText('tasks', tasksProblem)}
            </p>
          ) : (
            <Distribution segments={distribution} />
          )}
        </div>
        <RecentTasks
          tasks={tasksProblem ? undefined : tasksData?.items}
          isLoading={tasksLoading}
          problem={tasksProblem}
          isTruncated={tasksTruncated}
        />
      </section>
    </Page>
  )
}
