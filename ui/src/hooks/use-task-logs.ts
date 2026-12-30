import { useState, useEffect, useRef, useCallback } from 'react'
import { useAuthStore } from '@/stores/auth'
import { API_BASE_URL } from '@/lib/constants'
import { apiErrorMessage } from '@/lib/api-client'
import { useUIStore } from '@/stores/ui'
import type { TaskPhase } from '@/schemas/task'
import { isTaskInFlight } from '@/lib/task-phase'

const taskLogRequestIdleTimeoutMs = 30_000

interface InFlightLogRequest {
  controller: AbortController
  timeoutId: ReturnType<typeof setTimeout> | null
}

function splitLogLines(text: string): string[] {
  if (!text) return []
  const lines = text.split(/\r?\n/)
  if (lines[lines.length - 1] === '') lines.pop()
  return lines
}

interface LogsPayload {
  logs?: string
}

function linesFromText(text: string): string[] {
  try {
    return splitLogLines((JSON.parse(text) as LogsPayload).logs ?? '')
  } catch {
    return splitLogLines(text)
  }
}

function linesFromStream(lines: string[]): string[] {
  if (lines.length !== 1) return lines
  try {
    const { logs } = JSON.parse(lines[0]) as LogsPayload
    return logs ? splitLogLines(logs) : lines
  } catch {
    return lines
  }
}

async function readStreamLines(reader: ReadableStreamDefaultReader<Uint8Array>, onChunk: () => void): Promise<string[]> {
  const decoder = new TextDecoder()
  const lines: string[] = []
  let buffer = ''
  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    onChunk()
    buffer += decoder.decode(value, { stream: true })
    const parts = buffer.split(/\r?\n/)
    buffer = parts.pop() ?? ''
    lines.push(...parts)
  }
  if (buffer) lines.push(buffer)
  return lines
}

export function useTaskLogs(taskId: string, enabled = true, taskPhase?: TaskPhase) {
  const namespace = useUIStore((s) => s.namespace)
  const taskScope = `${namespace}\u0000${taskId}`
  const [stateScope, setStateScope] = useState(taskScope)
  const [logs, setLogs] = useState<string[]>([])
  const [isStreaming, setIsStreaming] = useState(false)
  const [isLive, setIsLive] = useState(false)
  const [settled, setSettled] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [forbidden, setForbidden] = useState(false)
  const [unavailable, setUnavailable] = useState<string | null>(null)
  const inFlightRef = useRef<InFlightLogRequest | null>(null)
  const pollRef = useRef<ReturnType<typeof setInterval> | null>(null)

  const fetchLogs = useCallback(async () => {
    if (!enabled || !taskId) {
      setIsStreaming(false)
      return
    }
    if (inFlightRef.current) return

    const token = useAuthStore.getState().token
    const running = isTaskInFlight(taskPhase)
    const controller = new AbortController()
    const request: InFlightLogRequest = { controller, timeoutId: null }
    const armIdleTimeout = () => {
      if (request.timeoutId !== null) clearTimeout(request.timeoutId)
      request.timeoutId = setTimeout(() => {
        request.timeoutId = null
        if (inFlightRef.current !== request) return

        inFlightRef.current = null
        controller.abort()
        setError('Log request timed out')
        setIsStreaming(false)
        setSettled(true)
      }, taskLogRequestIdleTimeoutMs)
    }

    inFlightRef.current = request
    armIdleTimeout()

    try {
      setIsStreaming(true)

      const params = new URLSearchParams({ namespace })
      if (running) {
        params.set('tailLines', '200')
      }

      const response = await fetch(
        `${API_BASE_URL}/tasks/${taskId}/logs?${params.toString()}`,
        {
          headers: token ? { Authorization: `Bearer ${token}` } : {},
          signal: controller.signal,
        }
      )

      if (controller.signal.aborted) return
      armIdleTimeout()

      if (response.status === 403) {
        setLogs([])
        setForbidden(true)
      }
      if (!response.ok) {
        const detail = apiErrorMessage(await response.text().catch(() => ''))
        if (controller.signal.aborted) return
        if (response.status === 404) {
          setError(null)
          setUnavailable(detail || 'No logs are available for this task yet')
          return
        }
        throw new Error(`Failed to fetch logs: ${detail || response.statusText}`)
      }
      setUnavailable(null)

      if (running) {
        const data = (await response.json()) as LogsPayload
        if (controller.signal.aborted) return
        setLogs(splitLogLines(data.logs ?? ''))
        setForbidden(false)
        setError(null)
        setIsLive(true)
        return
      }
      const reader = response.body?.getReader()
      setLogs(reader ? linesFromStream(await readStreamLines(reader, armIdleTimeout)) : linesFromText(await response.text()))
      if (controller.signal.aborted) return
      setForbidden(false)
      setError(null)
      setIsLive(false)
    } catch (err) {
      if (!controller.signal.aborted && err instanceof Error && err.name !== 'AbortError') {
        setError(err.message)
      }
    } finally {
      if (request.timeoutId !== null) {
        clearTimeout(request.timeoutId)
        request.timeoutId = null
      }
      if (inFlightRef.current === request) {
        inFlightRef.current = null
        setIsStreaming(false)
        setSettled(true)
      }
    }
  }, [taskId, enabled, taskPhase, namespace])

  useEffect(() => {
    setStateScope(taskScope)
    setLogs([])
    setIsStreaming(false)
    setIsLive(false)
    setSettled(false)
    setError(null)
    setForbidden(false)
    setUnavailable(null)
  }, [taskScope])

  useEffect(() => {
    void fetchLogs()

    if (pollRef.current) {
      clearInterval(pollRef.current)
      pollRef.current = null
    }

    if (enabled && isTaskInFlight(taskPhase)) {
      pollRef.current = setInterval(() => void fetchLogs(), 3000)
    }

    return () => {
      const request = inFlightRef.current
      if (request) {
        inFlightRef.current = null
        if (request.timeoutId !== null) {
          clearTimeout(request.timeoutId)
          request.timeoutId = null
        }
        request.controller.abort()
      }
      if (pollRef.current) {
        clearInterval(pollRef.current)
        pollRef.current = null
      }
    }
  }, [fetchLogs, enabled, taskPhase])

  useEffect(() => {
    if (!isTaskInFlight(taskPhase) && isLive) {
      setIsLive(false)
      if (pollRef.current) {
        clearInterval(pollRef.current)
        pollRef.current = null
      }
      void fetchLogs()
    }
  }, [taskPhase, isLive, fetchLogs])

  const clear = useCallback(() => setLogs([]), [])

  const isCurrentScope = stateScope === taskScope

  return {
    logs: isCurrentScope ? logs : [],
    isLoading: enabled && Boolean(taskId) && !(isCurrentScope && settled),
    isStreaming: isCurrentScope ? isStreaming : false,
    isLive: isCurrentScope ? isLive : false,
    error: isCurrentScope ? error : null,
    forbidden: isCurrentScope && forbidden,
    unavailable: isCurrentScope ? unavailable : null,
    refetch: fetchLogs,
    clear,
  }
}
