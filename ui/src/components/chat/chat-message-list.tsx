import { useEffect, useRef } from 'react'
import { ScrollArea } from '@/components/ui/scroll-area'
import { ChatMessage } from './chat-message'
import { useChatStore } from '@/stores/chat'
import { Loader2 } from 'lucide-react'
import { OrcaMark } from '@/components/ui/orca-mark'
import { ChatSuggestions } from './chat-suggestions'

const NEAR_BOTTOM_PX = 80

function scrollViewport(root: HTMLElement | null) {
  return root?.querySelector<HTMLElement>('[data-slot="scroll-area-viewport"]') ?? null
}

export function ChatMessageList() {
  const messages = useChatStore((s) => s.messages)
  const isStreaming = useChatStore((s) => s.isStreaming)
  const scrollAreaRef = useRef<HTMLDivElement>(null)
  const followingRef = useRef(true)
  const hasMessages = messages.length > 0

  useEffect(() => {
    const el = scrollViewport(scrollAreaRef.current)
    if (!el) return
    const onScroll = () => {
      followingRef.current = el.scrollHeight - el.scrollTop - el.clientHeight <= NEAR_BOTTOM_PX
    }
    el.addEventListener('scroll', onScroll, { passive: true })
    return () => el.removeEventListener('scroll', onScroll)
  }, [hasMessages])

  useEffect(() => {
    const el = scrollViewport(scrollAreaRef.current)
    if (!el) return
    if (followingRef.current || messages[messages.length - 1]?.role === 'user') {
      el.scrollTop = el.scrollHeight
      followingRef.current = true
    }
  }, [messages, isStreaming])

  if (!hasMessages) {
    return (
      <div className="flex min-h-0 flex-1 flex-col items-center overflow-y-auto px-4 py-6">
        <div className="my-auto flex w-full max-w-3xl flex-col items-center gap-6">
          <div className="text-center">
            <OrcaMark className="mx-auto h-12 w-12" />
            <h2 className="mt-4 text-2xl font-extrabold tracking-tight">Orka Meta Agent</h2>
            <p className="mt-1 max-w-sm text-sm text-muted-foreground">
              Chat with the orchestrator to create and manage tasks, agents, and tools using natural language.
            </p>
          </div>
          <ChatSuggestions />
        </div>
      </div>
    )
  }

  return (
    <ScrollArea scrollRegionLabel="Conversation" className="min-h-0 flex-1" viewportClassName="[&>div]:block!" ref={scrollAreaRef}>
      <div role="log" aria-label="Messages" className="mx-auto max-w-3xl space-y-2 px-4 py-4">
        {messages.map((msg) => (
          <ChatMessage key={msg.id} message={msg} />
        ))}
        {isStreaming && (
          <div className="flex items-center gap-2 py-2 font-mono text-[11px] text-muted-foreground">
            <Loader2 className="h-3 w-3 animate-spin" aria-hidden="true" />
            <span>Thinking...</span>
          </div>
        )}
      </div>
    </ScrollArea>
  )
}
