import { useState, type SubmitEvent } from 'react'
import { Link } from '@tanstack/react-router'
import { useAppNavigate } from '@/hooks/use-app-navigate'
import { ArrowRight } from 'lucide-react'
import { useChatStore } from '@/stores/chat'

const shortcuts = [
  { label: 'Ask a model', type: 'ai' },
  { label: 'Run a coding agent', type: 'agent' },
  { label: 'Run a command', type: 'container' },
] as const

export function HandOff() {
  const navigate = useAppNavigate()
  const setDraft = useChatStore((s) => s.setDraft)
  const [text, setText] = useState('')

  const submit = (event: SubmitEvent<HTMLFormElement>) => {
    event.preventDefault()
    const trimmed = text.trim()
    if (!trimmed) return
    setDraft(trimmed)
    setText('')
    void navigate({ to: '/chat' })
  }

  return (
    <div data-slot="home-hero-handoff" className="flex max-w-[720px] min-w-0 flex-col gap-3">
      <form
        onSubmit={submit}
        className="flex min-w-0 items-center gap-2 rounded-lg bg-code-foreground p-1.5 pl-3.5 text-code focus-within:outline-2 focus-within:outline-offset-2 focus-within:outline-ring"
      >
        <label htmlFor="home-hand-off" className="sr-only">Describe what you want done</label>
        <input
          id="home-hand-off"
          value={text}
          onChange={(e) => setText(e.target.value)}
          placeholder="Describe a task…"
          autoComplete="off"
          className="h-10 min-w-0 flex-1 truncate bg-transparent text-base text-code outline-none placeholder:text-code/60"
        />
        <button
          type="submit"
          className="inline-flex h-10 shrink-0 items-center gap-2 rounded-md bg-code px-4 text-sm font-semibold text-code-foreground outline-none focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
        >
          <span className="max-[480px]:sr-only">Hand it off</span>
          <ArrowRight className="size-4" aria-hidden="true" />
        </button>
      </form>
      <div className="flex flex-wrap items-center gap-2 text-[13px]">
        <span className="label-mono text-muted-foreground">Or start with</span>
        {shortcuts.map((shortcut) => (
          <Link
            key={shortcut.type}
            to="/tasks/new"
            search={{ type: shortcut.type }}
            className="inline-flex h-9 items-center rounded-full border border-border bg-code/55 px-3 font-medium text-code-foreground outline-none hover:bg-code focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
          >
            {shortcut.label}
          </Link>
        ))}
      </div>
    </div>
  )
}
