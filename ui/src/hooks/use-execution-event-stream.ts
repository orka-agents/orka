import { useCallback, useEffect, useRef, useState } from 'react'
import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'
import { maxSeq, SSEFrameBuffer, type ExecutionEventFrame } from '@/lib/execution-events'
import type { ExecutionEvent, StreamComplete } from '@/schemas/execution-event'

export type ExecutionStreamStatus =
  | 'idle'
  | 'connecting'
  | 'streaming'
  | 'complete'
  | 'error'
  | 'unsupported'

export interface UseExecutionEventStreamOptions {
  url: string
  enabled: boolean
  after?: number
  reconnectDelayMs?: number
}

export interface UseExecutionEventStreamResult {
  events: ExecutionEvent[]
  lastSeq: number
  status: ExecutionStreamStatus
  error: string | null
  streamComplete: StreamComplete | null
  isFollowing: boolean
  stop: () => void
  restart: () => void
}

type ConnectDisposition = 'complete' | 'closed' | 'error' | 'aborted' | 'unsupported'

const DEFAULT_RECONNECT_DELAY = 2000
const MAX_RECONNECT_DELAY = 30000
const MAX_ERROR_BACKOFF_STEPS = 5

export function reconnectBackoffMs(
  baseDelay: number,
  errorCount: number,
  maxDelay = MAX_RECONNECT_DELAY,
  maxSteps = MAX_ERROR_BACKOFF_STEPS,
): number {
  if (errorCount <= 0) return baseDelay
  const step = Math.min(errorCount, maxSteps)
  return Math.min(baseDelay * 2 ** (step - 1), maxDelay)
}

export function useExecutionEventStream(
  options: UseExecutionEventStreamOptions,
): UseExecutionEventStreamResult {
  const { url, enabled, after = 0, reconnectDelayMs = DEFAULT_RECONNECT_DELAY } = options
  const namespace = useUIStore((s) => s.namespace)

  const [events, setEvents] = useState<ExecutionEvent[]>([])
  const [lastSeq, setLastSeq] = useState(after)
  const [status, setStatus] = useState<ExecutionStreamStatus>('idle')
  const [error, setError] = useState<string | null>(null)
  const [streamComplete, setStreamComplete] = useState<StreamComplete | null>(null)

  const seenSeqRef = useRef<Set<number>>(new Set())
  const lastSeqRef = useRef(after)
  const abortRef = useRef<AbortController | null>(null)
  const stoppedRef = useRef(false)
  const reconnectTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const generationRef = useRef(0)
  const errorBackoffRef = useRef(0)

  const clearReconnectTimer = useCallback(() => {
    if (reconnectTimerRef.current) {
      clearTimeout(reconnectTimerRef.current)
      reconnectTimerRef.current = null
    }
  }, [])

  const acceptEvents = useCallback((incoming: ExecutionEvent[]) => {
    const fresh = incoming.filter((event) => {
      if (seenSeqRef.current.has(event.seq)) return false
      seenSeqRef.current.add(event.seq)
      return true
    })
    if (fresh.length === 0) return
    setEvents((prev) => {
      const next = [...prev, ...fresh]
      if (next.some((event, i) => i > 0 && next[i - 1].seq > event.seq)) next.sort((a, b) => a.seq - b.seq)
      return next
    })
    const highest = maxSeq(fresh, lastSeqRef.current)
    if (highest > lastSeqRef.current) {
      lastSeqRef.current = highest
      setLastSeq(highest)
    }
  }, [])

  const acceptComplete = useCallback((complete: StreamComplete) => {
    if (complete.lastSeq > lastSeqRef.current) {
      lastSeqRef.current = complete.lastSeq
      setLastSeq(complete.lastSeq)
    }
    setStreamComplete(complete)
  }, [])

  const acceptFrames = useCallback((frames: ExecutionEventFrame[]) => {
    const completeAt = frames.findIndex((frame) => frame.kind === 'complete')
    const accepted = completeAt === -1 ? frames : frames.slice(0, completeAt)
    acceptEvents(accepted.flatMap((frame) => (frame.kind === 'event' ? [frame.event] : [])))
    const complete = frames[completeAt]
    if (complete?.kind !== 'complete') return false
    acceptComplete(complete.complete)
    return true
  }, [acceptEvents, acceptComplete])

  const connect = useCallback(
    async (generation: number): Promise<ConnectDisposition> => {
      const token = useAuthStore.getState().token
      const controller = new AbortController()
      abortRef.current = controller

      const params = new URLSearchParams()
      if (namespace) params.set('namespace', namespace)
      params.set('after', String(lastSeqRef.current))
      const fullUrl = `${url}?${params.toString()}`

      let response: Response
      try {
        response = await fetch(fullUrl, {
          headers: token ? { Authorization: `Bearer ${token}` } : {},
          signal: controller.signal,
        })
      } catch (err) {
        if (controller.signal.aborted) return 'aborted'
        if (generation === generationRef.current) {
          setError(err instanceof Error ? err.message : 'stream connection failed')
        }
        return 'error'
      }

      if (!response.ok) {
        if (response.status === 401) {
          useAuthStore.getState().clearToken()
          if (generation === generationRef.current) {
            setError('unauthorized: please sign in again')
          }
          return 'unsupported'
        }
        if (response.status === 501) {
          if (generation === generationRef.current) {
            setError('execution event streaming is not enabled')
          }
          return 'unsupported'
        }
        if (generation === generationRef.current) {
          setError(`stream failed: ${response.status} ${response.statusText}`)
        }
        return 'error'
      }

      const reader = response.body?.getReader()
      if (!reader) {
        return 'closed'
      }

      if (generation === generationRef.current) {
        setStatus('streaming')
        setError(null)
      }

      const decoder = new TextDecoder()
      const frameBuffer = new SSEFrameBuffer()
      try {
        for (;;) {
          const { done, value } = await reader.read()
          if (done) break
          const chunk = decoder.decode(value, { stream: true })
          const frames = frameBuffer.push(chunk)
          if (frames.length > 0 && generation !== generationRef.current) return 'aborted'
          if (acceptFrames(frames)) return 'complete'
        }
        if (acceptFrames(frameBuffer.flush())) return 'complete'
      } catch (err) {
        if (controller.signal.aborted) return 'aborted'
        if (generation === generationRef.current) {
          setError(err instanceof Error ? err.message : 'stream read failed')
        }
        return 'error'
      }
      return 'closed'
    },
    [url, namespace, acceptFrames],
  )

  const runLoop = useCallback(
    async (generation: number) => {
      while (!stoppedRef.current && generation === generationRef.current) {
        if (generation === generationRef.current) setStatus('connecting')
        const disposition = await connect(generation)
        if (generation !== generationRef.current || stoppedRef.current) return
        if (disposition === 'complete') {
          setStatus('complete')
          return
        }
        if (disposition === 'unsupported') {
          setStatus('unsupported')
          return
        }
        if (disposition === 'aborted') {
          return
        }
        let delay = reconnectDelayMs
        if (disposition === 'error') {
          setStatus('error')
          errorBackoffRef.current = Math.min(errorBackoffRef.current + 1, MAX_ERROR_BACKOFF_STEPS)
          delay = reconnectBackoffMs(reconnectDelayMs, errorBackoffRef.current)
        } else {
          errorBackoffRef.current = 0
        }
        await new Promise<void>((resolve) => {
          reconnectTimerRef.current = setTimeout(resolve, delay)
        })
      }
    },
    [connect, reconnectDelayMs],
  )

  const teardown = useCallback(() => {
    clearReconnectTimer()
    abortRef.current?.abort()
    abortRef.current = null
  }, [clearReconnectTimer])

  const stop = useCallback(() => {
    stoppedRef.current = true
    generationRef.current += 1
    teardown()
    setStatus((prev) => (prev === 'complete' || prev === 'unsupported' ? prev : 'idle'))
  }, [teardown])

  const startFresh = useCallback(() => {
    stoppedRef.current = false
    generationRef.current += 1
    const generation = generationRef.current
    teardown()
    seenSeqRef.current = new Set()
    lastSeqRef.current = after
    errorBackoffRef.current = 0
    setEvents([])
    setLastSeq(after)
    setError(null)
    setStreamComplete(null)
    void runLoop(generation)
  }, [after, runLoop, teardown])

  const restart = startFresh

  useEffect(() => {
    if (!enabled) {
      stoppedRef.current = true
      generationRef.current += 1
      teardown()
      setStatus('idle')
      return
    }
    startFresh()
    return () => {
      generationRef.current += 1
      teardown()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [enabled, url, namespace, after])

  const isFollowing = status === 'connecting' || status === 'streaming'

  return { events, lastSeq, status, error, streamComplete, isFollowing, stop, restart }
}
