import { useCallback, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { useAppNavigate } from '@/hooks/use-app-navigate'
import { toast } from 'sonner'
import { api } from '@/lib/api-client'
import { buildRunAgainRequest, canRunAgain } from '@/lib/run-again'
import { actionErrorMessage } from '@/components/tasks/action-error'
import { useUIStore } from '@/stores/ui'
import type { AttentionTaskRef } from '@/schemas/attention'
import type { Task } from '@/schemas/task'
import { useCreateTask } from './use-tasks'

const inFlightSources = new Set<string>()

export function useRunAgain() {
  const createTask = useCreateTask()
  const queryClient = useQueryClient()
  const navigate = useAppNavigate()
  const namespace = useUIStore((s) => s.namespace)
  const [loadingSource, setLoadingSource] = useState(false)

  const createCopy = useCallback(
    async (source: Task) => {
      try {
        const created = await createTask.mutateAsync(buildRunAgainRequest(source, { namespace }))
        const createdName = created?.metadata?.name
        if (createdName) {
          toast.success(`Started ${createdName}`, {
            action: {
              label: 'Open',
              onClick: () => void navigate({ to: '/tasks/$taskId', params: { taskId: createdName } }),
            },
          })
        } else {
          toast.success('Task started')
        }
        return created
      } catch (err) {
        toast.error(actionErrorMessage('Failed to create task', err))
        return undefined
      }
    },
    [createTask, namespace, navigate],
  )

  const revalidateAndCopy = useCallback(
    async (ref: AttentionTaskRef) => {
      const { name, uid } = ref
      if (!uid || ref.namespace !== namespace) {
        toast.error('This task is unavailable in the current namespace. Refresh and try again.')
        return undefined
      }
      setLoadingSource(true)
      let source: Task
      try {
        source = await queryClient.fetchQuery({
          queryKey: ['task', name, namespace],
          queryFn: () => api.get<Task>(`/tasks/${name}`, { namespace }),
          staleTime: 0,
        })
      } catch (err) {
        toast.error(actionErrorMessage('Failed to load task', err))
        return undefined
      } finally {
        setLoadingSource(false)
      }
      if (
        useUIStore.getState().namespace !== namespace ||
        source.metadata.namespace !== namespace ||
        source.metadata.name !== name ||
        source.metadata.uid !== uid ||
        source.metadata.deletionTimestamp ||
        source.status?.phase !== 'Failed'
      ) {
        toast.error('The failed task has changed or is no longer available. Refresh and try again.')
        return undefined
      }
      if (!canRunAgain(source)) {
        toast.error('This task has settings the dashboard cannot copy. Use Fork or recreate it.')
        return undefined
      }
      return createCopy(source)
    },
    [namespace, queryClient, createCopy],
  )

  const runAgainFromRef = useCallback(
    async (ref: AttentionTaskRef) => {
      const key = `${ref.namespace}/${ref.uid || ref.name}`
      if (inFlightSources.has(key)) return undefined
      inFlightSources.add(key)
      try {
        return await revalidateAndCopy(ref)
      } finally {
        inFlightSources.delete(key)
      }
    },
    [revalidateAndCopy],
  )

  return { runAgainFromRef, isPending: loadingSource || createTask.isPending }
}
