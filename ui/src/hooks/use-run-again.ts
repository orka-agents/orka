import { useCallback, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { useAppNavigate } from '@/hooks/use-app-navigate'
import { toast } from 'sonner'
import { api } from '@/lib/api-client'
import { buildRunAgainRequest, canRunAgain } from '@/lib/run-again'
import { actionErrorMessage } from '@/components/tasks/action-error'
import { useUIStore } from '@/stores/ui'
import type { Task } from '@/schemas/task'
import { useCreateTask } from './use-tasks'

export function useRunAgain() {
  const createTask = useCreateTask()
  const queryClient = useQueryClient()
  const navigate = useAppNavigate()
  const namespace = useUIStore((s) => s.namespace)
  const [loadingSource, setLoadingSource] = useState(false)

  const runAgain = useCallback(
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

  const runAgainByName = useCallback(
    async (name: string) => {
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
      if (!canRunAgain(source)) {
        toast.error('This task has settings the dashboard cannot copy. Use Fork or recreate it.')
        return undefined
      }
      return runAgain(source)
    },
    [namespace, queryClient, runAgain],
  )

  return { runAgain, runAgainByName, isPending: loadingSource || createTask.isPending }
}
