import { useQuery, useMutation, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { ApiError, api, isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { isPaginationProtocolError, pageParams, pollUnlessForbidden, retryUnlessForbidden, maxListWalkPages, walkAllPages, type ListResponse } from '@/lib/list-api'
import { maxTaskPageLimit, taskCountsParams, taskPageParams, type TaskCounts, type TaskCountsResponse, type TaskListFilters, type TaskListView } from '@/lib/task-list'
import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import type { ExecutionEvent, Task, TaskEventsResponse } from '@/schemas/task'
import { useStickyQueryError } from './use-sticky-query-error'

export const taskListSettleDelayMs = 1000

function refreshTaskLists(queryClient: QueryClient) {
  const refresh = () => void queryClient.invalidateQueries({ queryKey: ['tasks'] })
  window.setTimeout(refresh, taskListSettleDelayMs)
  refresh()
}

function fetchTaskListPage(namespace: string, limit: string, continueToken?: string) {
  return api.get<ListResponse<Task>>('/tasks', pageParams({ namespace, limit }, continueToken))
}

export function useTaskListAll(pageLimit = '100', refetchInterval: number | false = 10000) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  const query = useQuery({
    queryKey: ['tasks', 'all', namespace, pageLimit],
    enabled: Boolean(token),
    queryFn: () => walkAllPages(
      (continueToken) => fetchTaskListPage(namespace, pageLimit, continueToken),
      { subject: 'task list', maxPages: maxListWalkPages },
    ),
    retry: (failureCount, error) =>
      !isForbiddenError(error) && !isPaginationProtocolError(error) && failureCount < 3,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
  const error = useStickyQueryError(query)
  return { ...query, error, isLoading: query.isLoading && !error }
}

function samePageScope(previousKey: readonly unknown[] | undefined, namespace: string, params: Record<string, string>): boolean {
  if (previousKey?.[2] !== namespace) return false
  const previous = previousKey[3] as Record<string, string>
  return ['phase', 'active', 'group'].every((name) => previous[name] === params[name])
}

export interface TaskPageOptions {
  filters?: TaskListFilters
  limit: number
  cursor?: string
  view?: TaskListView
  enabled?: boolean
  refetchInterval?: number | false
}

export function useTaskPage({ filters = {}, limit, cursor, view, enabled = true, refetchInterval = 10000 }: TaskPageOptions) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  const params = taskPageParams(namespace, filters, limit, view)
  const query = useQuery({
    queryKey: ['tasks', 'page', namespace, params, cursor ?? ''],
    enabled: enabled && Boolean(token),
    queryFn: () => api.get<ListResponse<Task>>('/tasks', pageParams(params, cursor)),
    placeholderData: (previous, previousQuery) => (samePageScope(previousQuery?.queryKey, namespace, params) ? previous : undefined),
    retry: retryUnlessForbidden,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
  const error = useStickyQueryError(query)
  return { ...query, error, isLoading: query.isLoading && !error }
}

function useTaskWalk(name: string, filters: TaskListFilters, maxPages: number, refetchInterval: number | false) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  const params = taskPageParams(namespace, filters, maxTaskPageLimit)
  const query = useQuery({
    queryKey: ['tasks', name, namespace],
    enabled: Boolean(token),
    queryFn: () => walkAllPages(
      (continueToken) => api.get<ListResponse<Task>>('/tasks', pageParams(params, continueToken)),
      { subject: 'task list', maxPages },
    ),
    retry: (failureCount, error) =>
      !isForbiddenError(error) && !isPaginationProtocolError(error) && failureCount < 3,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
  const error = useStickyQueryError(query)
  return { ...query, error, isLoading: query.isLoading && !error }
}

export function useActiveTasks(refetchInterval: number | false = 10000) {
  return useTaskWalk('active', { active: true }, maxListWalkPages, refetchInterval)
}

export const chartedTaskWindow = '6h'
export const maxChartedTaskPages = 4

export function useChartedTasks(refetchInterval: number | false = 30000) {
  return useTaskWalk('charted', { activeWithin: chartedTaskWindow }, maxChartedTaskPages, refetchInterval)
}

export function useNeedsYouTasks(refetchInterval: number | false = 30000) {
  return useTaskPage({ filters: { group: 'needsYou' }, limit: 50, refetchInterval })
}

export interface TaskCountsOptions {
  filters?: TaskListFilters
  enabled?: boolean
  refetchInterval?: number | false
}

export function useTaskCounts({ filters = {}, enabled = true, refetchInterval = 10000 }: TaskCountsOptions = {}) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  const params = taskCountsParams(namespace, filters)
  const query = useQuery({
    queryKey: ['tasks', 'counts', namespace, params],
    enabled: enabled && Boolean(token),
    queryFn: async (): Promise<TaskCounts> => (await api.get<TaskCountsResponse>('/tasks', params)).counts,
    placeholderData: (previous, previousQuery) => (samePageScope(previousQuery?.queryKey, namespace, params) ? previous : undefined),
    retry: retryUnlessForbidden,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
  const error = useStickyQueryError(query)
  return { ...query, error, isLoading: query.isLoading && !error }
}

export function useTask(id: string, refetchInterval: number | false = 5000) {
  const namespace = useUIStore((s) => s.namespace)
  return useQuery({
    queryKey: ['task', id, namespace],
    queryFn: () => api.get<Task>(`/tasks/${id}`, { namespace }),
    retry: (failureCount, error) =>
      !isForbiddenError(error) && !isNotFoundError(error) && failureCount < 3,
    refetchInterval: (query) => {
      if (isForbiddenError(query.state.error)) return false
      if (isNotFoundError(query.state.error) && query.state.data !== undefined) return false
      return refetchInterval
    },
  })
}

export function useTaskResult(id: string, enabled = false, taskUID?: string) {
  const namespace = useUIStore((s) => s.namespace)
  return useQuery({
    queryKey: ['taskResult', id, namespace, taskUID ?? ''],
    queryFn: () =>
      api.get<{ result: string }>(`/tasks/${id}/result`, { namespace }),
    enabled: enabled && Boolean(id),
  })
}

export function useTaskChildren(id: string, enabled = true, taskUID?: string, refetchInterval: number | false = 10000) {
  const namespace = useUIStore((s) => s.namespace)
  return useQuery({
    queryKey: ['taskChildren', id, namespace, taskUID ?? ''],
    queryFn: () => api.get<ListResponse<Task>>(`/tasks/${id}/children`, { namespace }),
    enabled: enabled && Boolean(id),
    retry: retryUnlessForbidden,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
}

export function useCreateTask() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (body: Record<string, unknown>) =>
      api.post<Task>('/tasks', body),
    onSuccess: () => {
      refreshTaskLists(queryClient)
    },
  })
}

export function useDeleteTask() {
  const queryClient = useQueryClient()
  const namespace = useUIStore((s) => s.namespace)
  return useMutation({
    mutationFn: (id: string) => api.delete(`/tasks/${id}`, { namespace }),
    onSuccess: () => {
      refreshTaskLists(queryClient)
    },
  })
}

export interface TaskCancellation {
  namespace: string
  name: string
  phase: string
  requested: boolean
  message: string
}

export function useCancelTask() {
  const queryClient = useQueryClient()
  const namespace = useUIStore((s) => s.namespace)
  return useMutation({
    mutationFn: ({ id, uid, reason }: { id: string; uid?: string; reason?: string }) =>
      api.post<TaskCancellation>(`/tasks/${id}/cancel`, { ...(uid && { uid }), ...(reason && { reason }) }, { namespace }),
    onSuccess: (_result, { id }) => {
      refreshTaskLists(queryClient)
      void queryClient.invalidateQueries({ queryKey: ['task', id, namespace] })
    },
  })
}

const taskEventsPageLimit = '1000'

async function fetchTaskEvents(
  id: string,
  namespace: string,
  previous?: TaskEventsResponse,
): Promise<TaskEventsResponse> {
  let afterSeq = previous?.latestSeq ?? 0
  let targetLatestSeq: number | undefined
  let response: TaskEventsResponse | undefined
  let events: ExecutionEvent[] = [...(previous?.events ?? [])]
  let streamRestarted = false

  let keepFetching = true
  while (keepFetching) {
    const params: Record<string, string> = {
      namespace,
      limit: taskEventsPageLimit,
    }
    if (afterSeq > 0) {
      params.after = String(afterSeq)
    }

    const pageResponse = await api.get<TaskEventsResponse>(
      `/tasks/${id}/events`,
      params,
    )
    if (previous && pageResponse.latestSeq < afterSeq) {
      events = []
      afterSeq = 0
      targetLatestSeq = undefined
      response = undefined
      streamRestarted = true
      continue
    }
    response = pageResponse
    targetLatestSeq ??= pageResponse.latestSeq
    events.push(...pageResponse.events)

    const lastEvent = pageResponse.events[pageResponse.events.length - 1]
    const lastSeq = lastEvent?.seq ?? afterSeq
    if (lastSeq <= afterSeq) {
      keepFetching = false
      continue
    }
    afterSeq = lastSeq
    if (afterSeq >= targetLatestSeq || pageResponse.events.length === 0) {
      keepFetching = false
    }
  }

  const latestFetchedSeq = events.reduce(
    (latest, event) => Math.max(latest, event.seq),
    streamRestarted ? 0 : (previous?.latestSeq ?? 0),
  )

  const fetchedThroughServerLatest = response
    ? response.events.length === 0 || latestFetchedSeq >= response.latestSeq
    : false

  return {
    namespace: response?.namespace ?? previous?.namespace ?? namespace,
    streamType: response?.streamType ?? previous?.streamType ?? 'task',
    streamID: response?.streamID ?? previous?.streamID ?? id,
    afterSeq: previous?.afterSeq ?? 0,
    latestSeq: fetchedThroughServerLatest
      ? Math.max(response?.latestSeq ?? 0, latestFetchedSeq)
      : latestFetchedSeq,
    events,
  }
}

export function useTaskEvents(
  id: string,
  refetchInterval: number | false = 5000,
  taskUID?: string,
  enabled = true,
) {
  const queryClient = useQueryClient()
  const namespace = useUIStore((s) => s.namespace)
  const queryKey = ['taskEvents', id, namespace, taskUID ?? ''] as const
  return useQuery({
    queryKey,
    queryFn: () =>
      fetchTaskEvents(
        id,
        namespace,
        queryClient.getQueryData<TaskEventsResponse>(queryKey),
      ),
    enabled: enabled && Boolean(id),
    retry: (failureCount, error) =>
      !(error instanceof ApiError && (error.status === 501 || error.status === 404 || error.status === 403)) &&
      failureCount < 3,
    refetchInterval: (query) => {
      const error = query.state.error
      if (!(error instanceof ApiError)) return refetchInterval
      if (error.status === 501 || error.status === 403) return false
      if (error.status === 404 && query.state.data !== undefined) return false
      return refetchInterval
    },
  })
}
