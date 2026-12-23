import { useState, type SubmitEvent } from 'react'
import { Link } from '@tanstack/react-router'
import { useAppNavigate } from '@/hooks/use-app-navigate'
import { ArrowRight } from 'lucide-react'
import { Skeleton } from '@/components/ui/skeleton'
import { StatsCards } from './stats-cards'
import { attentionKindLabels } from '@/lib/attention-lanes'
import { useUIStore } from '@/stores/ui'
import { useChatStore } from '@/stores/chat'
import type { AttentionKind, AttentionResponse } from '@/schemas/attention'
import type { Task } from '@/schemas/task'
import type { LoadProblem } from '@/lib/load-problem'
import orcaHero from '@/assets/orca-hero.webp'

const kinds: AttentionKind[] = ['approval', 'outcomeUnknown', 'failed', 'podWaiting', 'monitorBlocked']

const numberWords = ['zero', 'one', 'two', 'three', 'four', 'five', 'six', 'seven', 'eight', 'nine', 'ten', 'eleven', 'twelve']

function attentionCountsText(counts: AttentionResponse['counts'] | undefined): string {
  return kinds
    .filter((kind) => (counts?.[kind] ?? 0) > 0)
    .map((kind) => `${counts?.[kind]} ${attentionKindLabels[kind].toLowerCase()}`)
    .join(' · ')
}

function attentionHeadline(total: number): string {
  if (total <= 0) return 'All clear.'
  if (total === 1) return 'One thing needs you.'
  const word = total < numberWords.length ? `${numberWords[total][0].toUpperCase()}${numberWords[total].slice(1)}` : total.toLocaleString()
  return `${word} things need you.`
}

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

interface HomeHeroProps {
  attention?: AttentionResponse
  attentionLoading?: boolean
  tasks?: Task[]
  tasksTruncated?: boolean
  tasksProblem?: LoadProblem
  tasksLoading?: boolean
}

export function HomeHero({ attention, attentionLoading, tasks, tasksTruncated, tasksProblem, tasksLoading }: HomeHeroProps) {
  const namespace = useUIStore((s) => s.namespace)
  const taskCount = tasks?.length ?? 0
  const total = attention?.total ?? 0
  const showArt = total > 0
  const counts = attentionCountsText(attention?.counts)

  return (
    <section
      aria-labelledby="home-hero-title"
      data-slot="home-hero"
      className="dark relative isolate flex flex-col gap-7 overflow-hidden rounded-xl border border-border bg-code px-5 py-8 text-code-foreground min-[700px]:px-10 min-[700px]:py-10"
    >
      {showArt && (
        <img
          src={orcaHero}
          alt=""
          aria-hidden="true"
          data-slot="home-hero-art"
          className="pointer-events-none absolute inset-y-0 right-0 -z-10 h-full w-2/3 object-cover object-[78%_30%] opacity-30 mix-blend-screen [mask-image:linear-gradient(to_right,transparent,black_60%)] min-[700px]:opacity-90"
        />
      )}
      <div className="flex max-w-[540px] min-w-0 flex-col gap-3.5">
        <span className="label-mono inline-flex items-center gap-2 text-muted-foreground">
          <span className="size-2 rounded-full bg-status-succeeded" aria-hidden="true" />
          {namespace} · {tasksLoading ? '…' : `${taskCount.toLocaleString()}${tasksTruncated ? '+' : ''} ${taskCount === 1 && !tasksTruncated ? 'task' : 'tasks'}`}
        </span>
        {attentionLoading ? (
          <Skeleton className="h-14 w-3/4" />
        ) : (
          <h2
            id="home-hero-title"
            className="text-[clamp(30px,9vw,64px)] leading-[0.96] font-extrabold tracking-[-0.05em] text-balance"
          >
            {attention ? attentionHeadline(total) : 'Attention unavailable.'}
          </h2>
        )}
        {counts && <p className="max-w-[46ch] text-base text-muted-foreground">{counts}</p>}
      </div>
      <HandOff />
      <div className="max-w-[540px] min-w-0">
        <StatsCards
          tasks={tasks}
          tasksTruncated={tasksTruncated}
          tasksProblem={tasksProblem}
          needYou={attention ? { total: attention.total, incomplete: attention.incomplete } : undefined}
          loading={{ tasks: tasksLoading, attention: attentionLoading }}
        />
      </div>
    </section>
  )
}
