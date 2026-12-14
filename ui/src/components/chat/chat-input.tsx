import { useState, useRef, useEffect } from 'react'
import { Button } from '@/components/ui/button'
import { Send, Square } from 'lucide-react'
import { useChatStore } from '@/stores/chat'

interface ChatInputProps {
  onSend: (message: string) => void
  disabled?: boolean
  disabledHint?: string
  textareaRef?: React.RefObject<HTMLTextAreaElement | null>
  controls?: React.ReactNode
}

export function ChatInput({ onSend, disabled = false, disabledHint, textareaRef: pageTextareaRef, controls }: ChatInputProps) {
  const [input, setInput] = useState('')
  const ownTextareaRef = useRef<HTMLTextAreaElement>(null)
  const textareaRef = pageTextareaRef ?? ownTextareaRef
  const isStreaming = useChatStore((s) => s.isStreaming)
  const stopRequested = useChatStore((s) => s.stopRequested)
  const requestStop = useChatStore((s) => s.requestStop)

  useEffect(() => {
    const consume = () => {
      const taken = useChatStore.getState().takeDraft()
      if (!taken) return
      setInput(taken)
      const el = textareaRef.current
      if (el) {
        el.focus()
        el.setSelectionRange(taken.length, taken.length)
      }
    }
    queueMicrotask(consume)
    return useChatStore.subscribe((state, prev) => {
      if (state.draft && state.draft !== prev.draft) consume()
    })
  }, [textareaRef])

  useEffect(() => {
    const el = textareaRef.current
    if (el) {
      el.style.height = 'auto'
      el.style.height = Math.min(el.scrollHeight, 200) + 'px'
    }
  }, [input, textareaRef])

  const handleSubmit = () => {
    const trimmed = input.trim()
    if (!trimmed || useChatStore.getState().isStreaming || disabled) return
    onSend(trimmed)
    setInput('')
  }

  const handleStop = () => {
    requestStop()
    textareaRef.current?.focus()
  }

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault()
      handleSubmit()
    }
  }

  return (
    <div className="px-4 pb-4 pt-2 md:px-6">
      <div className="mx-auto flex max-w-3xl flex-col gap-3 rounded-xl border-2 border-foreground bg-background p-3">
        <textarea
          ref={textareaRef}
          value={input}
          onChange={(e) => setInput(e.target.value)}
          onKeyDown={handleKeyDown}
          placeholder="Describe what you want done"
          rows={1}
          className="min-h-9 w-full min-w-0 resize-none bg-transparent px-1 py-1.5 text-sm placeholder:text-muted-foreground focus-visible:outline-none disabled:opacity-50"
        />
        <div className="flex flex-wrap items-center gap-2">
        {controls}
        <span className="hidden flex-1 sm:block" aria-hidden="true" />
        {isStreaming ? (
          <Button
            size="icon"
            variant="outline"
            onClick={handleStop}
            disabled={stopRequested}
            aria-label={stopRequested ? 'Stopping and ending chat' : 'Stop and end this chat'}
            title={stopRequested ? 'Stopping…' : 'Stop and end this chat (its history is deleted)'}
            className="h-9 w-9 shrink-0"
          >
            <Square className="h-4 w-4" />
          </Button>
        ) : (
          <Button
            size="icon"
            onClick={handleSubmit}
            disabled={!input.trim() || disabled}
            aria-label="Send message"
            title="Send message"
            className="h-9 w-9 shrink-0"
          >
            <Send className="h-4 w-4" />
          </Button>
        )}
        </div>
      </div>
      {disabled && disabledHint && (
        <p role="status" className="mx-auto mt-2 max-w-3xl px-1 text-xs text-muted-foreground">{disabledHint}</p>
      )}
    </div>
  )
}
