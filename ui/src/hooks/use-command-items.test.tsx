import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { renderHook } from '@testing-library/react'

const navigate = vi.fn()
const taskPage = vi.fn()
const taskState = { data: undefined as any, error: null as unknown }
const agentState = { data: undefined as any, isError: false }
const toolState = { data: undefined as any, isError: false }
const chatState = { data: undefined as any }

vi.mock('@tanstack/react-router', () => ({ useNavigate: () => navigate }))
vi.mock('@/hooks/use-tasks', () => ({ useTaskPage: (options: unknown) => { taskPage(options); return taskState } }))
vi.mock('@/hooks/use-agents', () => ({ useAgentList: () => agentState }))
vi.mock('@/hooks/use-tools', () => ({ useToolList: () => toolState }))
vi.mock('@/hooks/use-chat', () => ({ useChatConfig: () => chatState }))

import { useUIStore } from '@/stores/ui'
import { useTourStore } from '@/demo/tour/store'
import { useCommandItems } from './use-command-items'

const task = (name: string, agent?: string) => ({ metadata: { name }, spec: { type: 'agent', agentRef: agent ? { name: agent } : undefined } })

describe('useCommandItems', () => {
  beforeEach(() => {
    navigate.mockClear()
    taskPage.mockClear()
    taskState.data = { items: [task('deploy-api-1', 'releaser'), task('lint-run', 'linter')], metadata: {} }
    agentState.data = { items: [{ metadata: { name: 'releaser' } }, { metadata: { name: 'linter' } }] }
    toolState.data = { items: [{ name: 'release-notes', builtin: true, description: '' }] }
    chatState.data = undefined
  })
  afterEach(() => vi.unstubAllEnvs())

  it('lists only commands for an empty query, mirroring sidebar pages', () => {
    const { result } = renderHook(() => useCommandItems('', vi.fn()))
    expect(result.current).toHaveLength(1)
    const labels = result.current[0].items.map((item) => item.label)
    expect(labels).toContain('Go to Board')
    expect(labels).toContain('New task')
    expect(labels).toContain('Theme: Dark')
    expect(labels).toContain('Go to Operations')
    expect(labels).not.toContain('Take the tour')
    expect(taskPage).toHaveBeenLastCalledWith(expect.objectContaining({ enabled: false }))
  })

  it('adds the tour command in demo mode and starts it', () => {
    vi.stubEnv('MODE', 'demo')
    const start = vi.fn()
    useTourStore.setState({ start })
    const onDone = vi.fn()
    const { result } = renderHook(() => useCommandItems('tour', onDone))
    const item = result.current.find((group) => group.label === 'Commands')!.items[0]
    item.onSelect()
    expect(start).toHaveBeenCalled()
    expect(onDone).toHaveBeenCalled()
  })

  it('matches tasks by agent name and navigates to the detail page', () => {
    const { result } = renderHook(() => useCommandItems('releaser', vi.fn()))
    const tasks = result.current.find((group) => group.label === 'Tasks')!
    expect(tasks.items.map((item) => item.label)).toEqual(['deploy-api-1'])
    expect(taskPage).toHaveBeenLastCalledWith({ filters: { search: 'releaser' }, limit: 50, enabled: true })
    tasks.items[0].onSelect()
    expect(navigate).toHaveBeenCalledWith({ to: '/tasks/$taskId', params: { taskId: 'deploy-api-1' } })
    expect(result.current.map((group) => group.label)).toEqual(['Tasks', 'Agents', 'Tools', 'Commands'])
  })

  it('applies the theme command and flags truncated lists', () => {
    taskState.data = { items: [task('lint-run')], metadata: { continue: 'more' } }
    const { result } = renderHook(() => useCommandItems('dark', vi.fn()))
    result.current.find((group) => group.label === 'Commands')!.items[0].onSelect()
    expect(useUIStore.getState().theme).toBe('dark')
    const tasks = result.current.find((group) => group.label === 'Tasks')!
    expect(tasks.truncatedNote).toBe('Showing matches from the loaded tasks only.')
  })

  it('returns empty groups while lists are still loading', () => {
    taskState.data = undefined
    agentState.data = undefined
    toolState.data = undefined
    const { result } = renderHook(() => useCommandItems('zzz', vi.fn()))
    expect(result.current.every((group) => group.items.length === 0)).toBe(true)
  })

  it('reports lists that are still searching or could not be searched', () => {
    const group = (groups: ReturnType<typeof useCommandItems>, label: string) => groups.find((entry) => entry.label === label)
    taskState.data = undefined
    const { result, rerender } = renderHook(() => useCommandItems('deploy', vi.fn()))
    expect(group(result.current, 'Tasks')?.pending).toBe(true)

    taskState.error = new Error('boom')
    agentState.isError = true
    try {
      rerender()
      expect(group(result.current, 'Tasks')).toMatchObject({ pending: false, problem: 'Could not search tasks.' })
      expect(group(result.current, 'Agents')?.problem).toBe('Could not search agents.')
      expect(group(result.current, 'Tools')?.problem).toBeUndefined()
    } finally {
      taskState.error = null
      agentState.isError = false
    }
  })
})
