import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ApiError, api } from '@/lib/api-client'
import { executionEventApiPath } from '@/lib/execution-events'
import { pageParams, pollUnlessForbidden, retryUnlessForbidden } from '@/lib/list-api'
import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import type { AttentionResponse } from '@/schemas/attention'
import type { Approval } from '@/schemas/execution-event'

export function useAttention(limit = 50, refetchInterval: number | false = 15000) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  return useQuery({
    queryKey: ['attention', namespace, limit],
    enabled: Boolean(token),
    queryFn: () => api.get<AttentionResponse>('/attention', { namespace, limit: String(limit) }),
    retry: retryUnlessForbidden,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
}

export interface AttentionWalk extends AttentionResponse {
  truncated: boolean
}

export function useAttentionAll(refetchInterval: number | false = 10000) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  return useQuery({
    queryKey: ['attention', 'all', namespace],
    enabled: Boolean(token),
    queryFn: async (): Promise<AttentionWalk> => {
      const board = await api.get<AttentionResponse>('/attention', { namespace, board: 'true' })
      return { ...board, metadata: {}, truncated: Boolean(board.metadata?.continue) }
    },
    retry: retryUnlessForbidden,
    refetchInterval: pollUnlessForbidden(refetchInterval),
  })
}

export const isTerminalInboxError = (error: unknown) => error instanceof ApiError && (error.status === 403 || error.status === 501)

export function usePendingApprovals(limit = 100, refetchInterval: number | false = 10000) {
  const namespace = useUIStore((s) => s.namespace)
  const token = useAuthStore((s) => s.token)
  return useInfiniteQuery({
    queryKey: ['approvals', 'pending', namespace, limit],
    enabled: Boolean(token),
    queryFn: ({ pageParam }) =>
      api.get<AttentionResponse>('/approvals', pageParams({ namespace, status: 'pending', limit: String(limit) }, pageParam || undefined)),
    initialPageParam: '',
    getNextPageParam: (lastPage) => lastPage.metadata?.continue || undefined,
    retry: (failureCount, error) => !isTerminalInboxError(error) && failureCount < 3,
    refetchInterval: (query) => (isTerminalInboxError(query.state.error) ? false : refetchInterval),
  })
}

export interface InboxDecisionVariables {
  taskName: string
  taskUID: string
  approvalId: string
  decision: 'approve' | 'decline'
  reason?: string
}

export type InboxDecisionResult =
  | { outcome: 'decided'; approval: Approval }
  | { outcome: 'alreadyDecided'; message: string }

export function useInboxDecision() {
  const queryClient = useQueryClient()
  const namespace = useUIStore((s) => s.namespace)
  return useMutation({
    mutationFn: async ({ taskName, taskUID, approvalId, decision, reason }: InboxDecisionVariables): Promise<InboxDecisionResult> => {
      try {
        const approval = await api.post<Approval>(
          executionEventApiPath.taskApprovalDecision(taskName, approvalId),
          { decision, reason },
          { namespace, uid: taskUID },
        )
        return { outcome: 'decided', approval }
      } catch (error) {
        if (error instanceof ApiError && (error.status === 409 || error.status === 410)) {
          return { outcome: 'alreadyDecided', message: error.message }
        }
        throw error
      }
    },
    onSettled: (_data, _error, variables) => {
      void queryClient.invalidateQueries({ queryKey: ['approvals'] })
      void queryClient.invalidateQueries({ queryKey: ['attention'] })
      void queryClient.invalidateQueries({ queryKey: ['taskApprovals', variables.taskName, namespace] })
    },
  })
}
