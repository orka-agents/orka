import { useMemo } from 'react'
import { useNavigate } from '@tanstack/react-router'
import { useAgentList } from '@/hooks/use-agents'
import { useChatConfig } from '@/hooks/use-chat'
import { useDebouncedValue } from '@/hooks/use-debounced-value'
import { useTaskPage } from '@/hooks/use-tasks'
import { useToolList } from '@/hooks/use-tools'
import { useTourStore } from '@/demo/tour/store'
import { rankMatches } from '@/lib/command-search'
import { normalizeTaskSearch } from '@/lib/task-list'
import { useUIStore, type ThemePreference } from '@/stores/ui'

export type CommandGroupLabel = 'Tasks' | 'Agents' | 'Tools' | 'Commands'

export interface CommandItem {
  id: string
  label: string
  hint?: string
  onSelect: () => void
}

export interface CommandGroup {
  label: CommandGroupLabel
  items: CommandItem[]
  truncatedNote?: string
  pending?: boolean
  problem?: string
}

const PAGES = [
  { to: '/', label: 'Home' },
  { to: '/operations', label: 'Operations' },
  { to: '/chat', label: 'Chat' },
  { to: '/tasks', label: 'Tasks' },
  { to: '/kanban', label: 'Board' },
  { to: '/approvals', label: 'Approvals' },
  { to: '/monitors', label: 'Monitors' },
  { to: '/security', label: 'Security' },
  { to: '/gateways', label: 'Gateways' },
  { to: '/agents', label: 'Agents' },
  { to: '/tools', label: 'Tools' },
  { to: '/runtimes', label: 'Runtimes' },
  { to: '/sessions', label: 'Sessions' },
  { to: '/settings/connectors', label: 'Connectors' },
  { to: '/usage', label: 'Usage' },
] as const

const THEME_LABELS: { value: ThemePreference; label: string }[] = [
  { value: 'system', label: 'System' },
  { value: 'light', label: 'Light' },
  { value: 'dark', label: 'Dark' },
]

const taskMatchLimit = 50
const searchDebounceMs = 150

const truncatedNote = (noun: string) => `Showing matches from the loaded ${noun} only.`

const problemNote = (noun: string) => `Could not search ${noun}.`

export function useCommandItems(query: string, onDone: () => void): CommandGroup[] {
  const navigate = useNavigate()
  const setTheme = useUIStore((s) => s.setTheme)
  const startTour = useTourStore((s) => s.start)
  const chatConfig = useChatConfig()
  const taskSearch = normalizeTaskSearch(useDebouncedValue(query, searchDebounceMs))
  const tasks = useTaskPage({ filters: { search: taskSearch }, limit: taskMatchLimit, enabled: taskSearch !== '' })
  const agents = useAgentList()
  const tools = useToolList()
  const demo = import.meta.env.MODE === 'demo'
  const connectorsOff = chatConfig.data?.connectorsEnabled === false

  const taskItems = tasks.error ? undefined : tasks.data?.items
  const tasksFailed = Boolean(tasks.error)
  const tasksPending = !tasksFailed && (normalizeTaskSearch(query) !== taskSearch || !tasks.data || tasks.isPlaceholderData)
  const agentsFailed = agents.isError
  const agentsPending = agents.isLoading
  const toolsFailed = tools.isError
  const toolsPending = tools.isLoading
  const taskTruncated = Boolean(tasks.data?.metadata?.continue)
  const agentItems = agents.isError ? undefined : agents.data?.items
  const agentTruncated = Boolean(agents.data?.truncated || agents.data?.metadata?.continue)
  const toolItems = tools.isError ? undefined : tools.data?.items
  const toolTruncated = Boolean(tools.data?.truncated || tools.data?.metadata?.continue)

  return useMemo(() => {
    const done = (fn: () => void) => () => {
      fn()
      onDone()
    }
    const go = (to: (typeof PAGES)[number]['to'] | '/tasks/new' | '/agents/new' | '/monitors/create/new') => () => {
      void navigate({ to })
    }

    const commands: CommandItem[] = [
      ...PAGES.filter((page) => page.to !== '/settings/connectors' || !connectorsOff).map((page) => ({
        id: `go:${page.to}`,
        label: `Go to ${page.label}`,
        onSelect: done(go(page.to)),
      })),
      { id: 'new:task', label: 'New task', onSelect: done(go('/tasks/new')) },
      { id: 'new:agent', label: 'New agent', onSelect: done(go('/agents/new')) },
      { id: 'new:monitor', label: 'New monitor', onSelect: done(go('/monitors/create/new')) },
      ...THEME_LABELS.map(({ value, label }) => ({
        id: `theme:${value}`,
        label: `Theme: ${label}`,
        onSelect: done(() => setTheme(value)),
      })),
      ...(demo ? [{ id: 'tour', label: 'Take the tour', onSelect: done(startTour) }] : []),
    ]

    if (!query.trim()) return [{ label: 'Commands', items: commands }]

    const groups: CommandGroup[] = []

    const taskMatches = rankMatches(taskItems ?? [], query, (task) => ({
      primary: task.metadata.name,
      secondary: [task.spec.agentRef?.name, task.spec.type],
    }))
    groups.push({
      label: 'Tasks',
      items: taskMatches.items.map((task) => ({
        id: `task:${task.metadata.name}`,
        label: task.metadata.name,
        hint: task.spec.agentRef?.name ?? task.spec.type,
        onSelect: done(() => void navigate({ to: '/tasks/$taskId', params: { taskId: task.metadata.name } })),
      })),
      truncatedNote: taskTruncated ? truncatedNote('tasks') : undefined,
      pending: tasksPending,
      problem: tasksFailed ? problemNote('tasks') : undefined,
    })

    const agentMatches = rankMatches(agentItems ?? [], query, (agent) => ({ primary: agent.metadata.name }))
    groups.push({
      label: 'Agents',
      items: agentMatches.items.map((agent) => ({
        id: `agent:${agent.metadata.name}`,
        label: agent.metadata.name,
        onSelect: done(() => void navigate({ to: '/agents/$agentId', params: { agentId: agent.metadata.name } })),
      })),
      truncatedNote: agentTruncated ? truncatedNote('agents') : undefined,
      pending: agentsPending,
      problem: agentsFailed ? problemNote('agents') : undefined,
    })

    const toolMatches = rankMatches(toolItems ?? [], query, (tool) => ({ primary: tool.name }))
    groups.push({
      label: 'Tools',
      items: toolMatches.items.map((tool) => ({
        id: `tool:${tool.name}`,
        label: tool.name,
        onSelect: done(() => void navigate({ to: '/tools/$toolName', params: { toolName: tool.name } })),
      })),
      truncatedNote: toolTruncated ? truncatedNote('tools') : undefined,
      pending: toolsPending,
      problem: toolsFailed ? problemNote('tools') : undefined,
    })

    const commandMatches = rankMatches(commands, query, (command) => ({ primary: command.label }))
    groups.push({ label: 'Commands', items: commandMatches.items })

    return groups
  }, [query, onDone, navigate, setTheme, startTour, demo, connectorsOff, taskItems, taskTruncated, tasksPending, tasksFailed, agentItems, agentTruncated, agentsPending, agentsFailed, toolItems, toolTruncated, toolsPending, toolsFailed])
}
