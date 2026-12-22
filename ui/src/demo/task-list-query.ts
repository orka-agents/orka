import type { ListResponse } from '@/lib/list-api'
import type { TaskCounts, TaskCountsResponse } from '@/lib/task-list'
import { matchesTaskFilter } from '@/lib/task-filter'
import { taskGroup } from '@/lib/task-groups'
import { isTaskTerminal } from '@/lib/task-phase'
import { taskPhaseSchema, type Task, type TaskPhase } from '@/schemas/task'

const cursorPrefix = 'orka1.'
const defaultLimit = 100
const maxLimit = 500
const activeWaitStates = new Set(['Requested', 'Waiting', 'Resuming'])

export type TaskListQueryResult =
  | { status: 200; body: ListResponse<Task> | (ListResponse<Task> & TaskCountsResponse) }
  | { status: 400; message: string }

function phaseOf(task: Task): TaskPhase {
  return task.status?.phase ?? 'Pending'
}

function isActive(task: Task): boolean {
  if (!isTaskTerminal(phaseOf(task))) return true
  if (activeWaitStates.has(task.status?.wait?.state ?? '')) return true
  return task.status?.conditions?.some((c) => c.type === 'WaitingForCapacity' && c.status === 'True') ?? false
}

function createdAt(task: Task): number {
  const time = Date.parse(task.metadata.creationTimestamp ?? '')
  return Number.isNaN(time) ? 0 : time
}

function compareNames(a: Task, b: Task): number {
  return a.metadata.name < b.metadata.name ? -1 : a.metadata.name > b.metadata.name ? 1 : 0
}

function countTasks(tasks: Task[]): TaskCounts {
  const counts: TaskCounts = { total: tasks.length, active: 0, phases: {}, groups: {} }
  for (const task of tasks) {
    const phase = phaseOf(task)
    const group = taskGroup(task)
    counts.phases[phase] = (counts.phases[phase] ?? 0) + 1
    counts.groups[group] = (counts.groups[group] ?? 0) + 1
    if (isActive(task)) counts.active += 1
  }
  return counts
}

function windowMs(value: string): number | undefined {
  const match = /^(\d+)(h|m|s)$/.exec(value)
  if (!match) return undefined
  return Number(match[1]) * { h: 3_600_000, m: 60_000, s: 1000 }[match[2] as 'h' | 'm' | 's']
}

export function queryTaskList(all: Task[], params: URLSearchParams): TaskListQueryResult {
  const view = params.get('view') || 'full'
  const sort = params.get('sort') || 'name'
  const cursor = params.get('continue') || ''
  if (!['full', 'summary', 'counts'].includes(view)) return { status: 400, message: 'invalid view: expected full, summary, or counts' }
  if (!['name', 'newest'].includes(sort)) return { status: 400, message: 'invalid sort: expected name or newest' }

  let tasks = all
  const rawPhases = params.get('phase')
  if (rawPhases) {
    const phases = new Set<string>()
    for (const raw of rawPhases.split(',')) {
      const phase = taskPhaseSchema.options.find((option) => option.toLowerCase() === raw.trim().toLowerCase())
      if (!phase) return { status: 400, message: `invalid phase "${raw.trim()}"` }
      phases.add(phase)
    }
    tasks = tasks.filter((task) => phases.has(phaseOf(task)))
  }
  const search = params.get('search')
  if (search) tasks = tasks.filter((task) => matchesTaskFilter({ ...task, status: { ...task.status, phase: phaseOf(task) } }, search))
  const active = params.get('active')
  if (active === 'true' || active === 'false') tasks = tasks.filter((task) => isActive(task) === (active === 'true'))
  else if (active) return { status: 400, message: 'invalid active: expected true or false' }

  const group = params.get('group')
  if (group) {
    if (!['needsYou', 'inProgress', 'finished'].includes(group)) return { status: 400, message: 'invalid group: expected needsYou, inProgress, or finished' }
    tasks = tasks.filter((task) => taskGroup(task) === group)
  }
  const activeWithin = params.get('activeWithin')
  if (activeWithin) {
    const window = windowMs(activeWithin)
    if (!window) return { status: 400, message: 'activeWithin must be a duration up to 168h0m0s' }
    const since = Date.now() - window
    tasks = tasks.filter((task) => !isTaskTerminal(phaseOf(task)) || Date.parse(task.status?.completionTime ?? '') >= since)
  }

  if (view === 'counts') {
    if (cursor) return { status: 400, message: 'continue cannot be used with view=counts' }
    return { status: 200, body: { items: [], metadata: {}, counts: countTasks(tasks) } }
  }

  const order = sort === 'newest' ? (a: Task, b: Task) => createdAt(b) - createdAt(a) || compareNames(a, b) : compareNames
  const sorted = [...tasks].sort(order)
  const rawLimit = params.get('limit')
  if (rawLimit === '0') return cursor ? { status: 400, message: 'continue cannot be used with limit=0' } : { status: 200, body: { items: sorted, metadata: {} } }
  const limit = Number(rawLimit ?? defaultLimit)
  if (!Number.isInteger(limit) || limit < 1) return { status: 400, message: 'limit must be at least 1' }
  let start = 0
  if (cursor) {
    const expected = `${cursorPrefix}${sort}.`
    if (!cursor.startsWith(expected)) return { status: 400, message: 'invalid continue token for tasks; restart the list from the first page' }
    const after = cursor.slice(expected.length)
    const last = all.find((task) => (task.metadata.uid || task.metadata.name) === after)
    start = last ? sorted.filter((task) => order(task, last) <= 0).length : 0
  }
  const items = sorted.slice(start, start + Math.min(limit, maxLimit))
  const last = items[items.length - 1]
  const more = start + items.length < sorted.length && last !== undefined
  return {
    status: 200,
    body: { items, metadata: more ? { continue: `${cursorPrefix}${sort}.${last.metadata.uid || last.metadata.name}` } : {} },
  }
}
