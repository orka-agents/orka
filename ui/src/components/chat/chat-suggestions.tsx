import { useChatStore } from '@/stores/chat'

const SUGGESTIONS = [
  { label: 'See what’s running', prompt: 'What’s running right now?' },
  { label: 'Check what needs you', prompt: 'What needs my attention?' },
  { label: 'Look into failures', prompt: 'Summarise the tasks that failed today' },
  { label: 'Build something new', prompt: 'Create an agent that triages new GitHub issues' },
] as const

export function ChatSuggestions() {
  const setDraft = useChatStore((s) => s.setDraft)
  return (
    <div className="grid w-full grid-cols-1 gap-3 sm:grid-cols-2">
      {SUGGESTIONS.map((s) => (
        <button
          key={s.label}
          type="button"
          onClick={() => setDraft(s.prompt)}
          className="flex flex-col gap-1.5 whitespace-normal rounded-[10px] border border-border bg-background p-4 text-left text-sm outline-none transition-colors hover:bg-muted focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
        >
          <span className="label-mono text-muted-foreground">{s.label}</span>
          <span>{s.prompt}</span>
        </button>
      ))}
    </div>
  )
}
