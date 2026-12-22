import type { TaskGroup } from '@/lib/task-groups'
import type { TaskPhase } from '@/schemas/task'

export interface TaskListFilters {
  phases?: readonly TaskPhase[]
  search?: string
  active?: boolean
  group?: TaskGroup
  activeWithin?: string
}

export type TaskListView = 'summary' | 'full'

export interface TaskCounts {
  total: number
  active: number
  phases: Partial<Record<TaskPhase, number>>
  groups: Partial<Record<TaskGroup, number>>
}

export interface TaskCountsResponse {
  counts: TaskCounts
}

export const maxTaskPageLimit = 500
export const maxTaskSearchLength = 256
export const maxTaskSearchTerms = 8

export function normalizeTaskSearch(search: string | undefined): string {
  if (!search) return ''
  const terms = search.trim().toLowerCase().split(/\s+/).filter(Boolean)
  return terms.slice(0, maxTaskSearchTerms).join(' ').slice(0, maxTaskSearchLength).trim()
}

function filterParams(namespace: string, filters: TaskListFilters): Record<string, string> {
  const params: Record<string, string> = { namespace }
  if (filters.phases?.length) params.phase = filters.phases.join(',')
  const search = normalizeTaskSearch(filters.search)
  if (search) params.search = search
  if (filters.active !== undefined) params.active = String(filters.active)
  if (filters.group) params.group = filters.group
  if (filters.activeWithin) params.activeWithin = filters.activeWithin
  return params
}

export function taskPageParams(namespace: string, filters: TaskListFilters, limit: number, view: TaskListView = 'summary'): Record<string, string> {
  return {
    ...filterParams(namespace, filters),
    limit: String(Math.max(1, Math.min(limit, maxTaskPageLimit))),
    view,
    sort: 'newest',
  }
}

export function taskCountsParams(namespace: string, filters: TaskListFilters = {}): Record<string, string> {
  return { ...filterParams(namespace, filters), view: 'counts' }
}
