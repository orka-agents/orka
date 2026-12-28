import { useEffect } from 'react'
import { toast } from 'sonner'
import { api } from '@/lib/api-client'
import { chatMessagesFromTranscript } from '@/lib/transcript'
import { useChatStore } from '@/stores/chat'
import { useUIStore } from '@/stores/ui'
import type { Session } from '@/schemas/session'

export function ChatResume({ sessionId, onDone }: { sessionId: string; onDone: () => void }) {
  const namespace = useUIStore((s) => s.namespace)
  const resumeSession = useChatStore((s) => s.resumeSession)

  useEffect(() => {
    const chat = useChatStore.getState()
    if (chat.currentSessionId === sessionId) {
      onDone()
      return
    }
    if (chat.isStreaming) {
      toast.error('Wait for the current reply to finish before opening another chat.')
      onDone()
      return
    }
    let active = true
    api.get<Session>(`/sessions/${encodeURIComponent(sessionId)}`, { namespace })
      .then((session) => {
        if (!active || useUIStore.getState().namespace !== namespace) return
        if (session.executionControl) {
          toast.error(`"${sessionId}" runs through an agent Task and cannot be continued in chat.`)
          return
        }
        resumeSession(session.name, chatMessagesFromTranscript(session.transcript))
      }, (err: unknown) => {
        if (active && useUIStore.getState().namespace === namespace) toast.error(`Could not open chat "${sessionId}": ${err instanceof Error ? err.message : 'unknown error'}`)
      })
      .finally(() => {
        if (active && useUIStore.getState().namespace === namespace) onDone()
      })
    return () => { active = false }
  }, [namespace, sessionId, onDone, resumeSession])

  return null
}
