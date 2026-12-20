import { queryTaskList } from '@/demo/task-list-query'
import type { ListResponse } from '@/lib/list-api'
import { taskCountsParams, taskPageParams, type TaskCounts } from '@/lib/task-list'
import type { TaskPageOptions } from '@/hooks/use-tasks'
import type { Task } from '@/schemas/task'

export function taskHooksOver(items: Task[], dataUpdatedAt: number) {
  const ask = <T>(params: Record<string, string>): T => {
    const result = queryTaskList(items, new URLSearchParams(params))
    if (result.status !== 200) throw new Error(result.message)
    return result.body as T
  }
  const loaded = <T>(data: T) => ({ data, dataUpdatedAt, error: null, isLoading: false, isFetching: false, isPlaceholderData: false })
  const page = ({ filters = {}, limit }: TaskPageOptions) => loaded(ask<ListResponse<Task>>(taskPageParams('default', filters, limit)))
  return {
    useTaskPage: page,
    useNeedsYouTasks: () => page({ filters: { group: 'needsYou' }, limit: 50 }),
    useChartedTasks: () => loaded({ items, metadata: {}, truncated: false }),
    useTaskCounts: () => loaded(ask<{ counts: TaskCounts }>(taskCountsParams('default')).counts),
  }
}
