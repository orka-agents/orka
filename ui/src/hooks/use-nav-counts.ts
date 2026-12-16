import { isLiveTask } from '@/lib/runtime-activity'
import { useAgentList } from './use-agents'
import { usePendingApprovals } from './use-attention'
import { useSessionListPages } from './use-sessions'
import { useTaskListFirstPage } from './use-tasks'
import { useToolList } from './use-tools'

export interface NavCount {
  count: number
  truncated: boolean
}

export interface NavCounts {
  tasks: NavCount | null
  liveTasks: number | null
  approvals: NavCount | null
  agents: NavCount | null
  tools: NavCount | null
  sessions: NavCount | null
}

interface PlainList {
  data?: { items: unknown[]; metadata?: { continue?: string }; truncated?: boolean }
  isError: boolean
}

function plainCount({ data, isError }: PlainList): NavCount | null {
  if (isError || !data) return null
  return { count: data.items.length, truncated: Boolean(data.truncated || data.metadata?.continue) }
}

export function useNavCounts(): NavCounts {
  const tasks = useTaskListFirstPage('100', 60000)
  const approvals = usePendingApprovals()
  const agents = useAgentList()
  const tools = useToolList()
  const sessions = useSessionListPages()

  const tasksList = tasks.error ? null : tasks.data
  const approvalPages = approvals.isError ? null : approvals.data?.pages
  const sessionPages = sessions.isError ? null : sessions.data?.pages

  let approvalCount: NavCount | null = null
  if (approvalPages && approvalPages.length > 0) {
    const loaded = new Set(approvalPages.flatMap((page) => page.items.map((item) => item.id))).size
    const total = approvalPages[0].total
    approvalCount = { count: Math.max(total, loaded), truncated: false }
  }

  return {
    tasks: tasksList ? { count: tasksList.items.length, truncated: tasksList.truncated } : null,
    liveTasks: tasksList ? tasksList.items.filter(isLiveTask).length : null,
    approvals: approvalCount,
    agents: plainCount(agents),
    tools: plainCount(tools),
    sessions: sessionPages
      ? { count: sessionPages.reduce((sum, page) => sum + page.items.length, 0), truncated: sessions.hasNextPage }
      : null,
  }
}
