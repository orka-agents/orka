import { useNavigate } from '@tanstack/react-router'
import { ChevronDown, ChevronUp, Compass, FileCode, SquareTerminal, X } from 'lucide-react'
import { Fragment, useEffect, useRef, useState, type ReactNode } from 'react'
import { Button } from '@/components/ui/button'
import { useSendMessage } from '@/hooks/use-chat'
import { useMediaQuery } from '@/hooks/use-media-query'
import { cn } from '@/lib/utils'
import { useChatStore } from '@/stores/chat'
import { useUIStore } from '@/stores/ui'
import { DEMO_NAMESPACE } from '../shared'
import { toYaml } from './manifests'
import { stopsIn, TOUR_STEPS, type TourStep } from './steps'
import { useTourStore } from './store'

const RAIL_MEDIA_QUERY = '(min-width: 1280px)'

const switchToSampleNamespace = () => useUIStore.getState().setNamespace(DEMO_NAMESPACE)

function useTour() {
  const { step, goTo, close } = useTourStore()
  const navigate = useNavigate()
  const go = (index: number) => {
    goTo(index)
    const route = TOUR_STEPS[index]?.route
    if (route) {
      switchToSampleNamespace()
      void navigate(route)
    }
  }
  return { step, current: TOUR_STEPS[step], go, close }
}

function Progress({ step }: { step: TourStep }) {
  if (!step.part) return null
  const stops = stopsIn(step.part)
  const index = stops.indexOf(step)
  return (
    <div className="space-y-2">
      <div className="flex gap-1" aria-hidden="true">
        {stops.map((stop, i) => (
          <span key={stop.title} className={cn('h-1 flex-1 rounded-sm', i <= index ? 'bg-foreground' : 'bg-border')} />
        ))}
      </div>
      <span className="block font-mono text-xs font-medium text-mute">
        {step.part === 'more' && 'More: '}Step {index + 1} of {stops.length}
      </span>
    </div>
  )
}

function StepBody({ step }: { step: TourStep }) {
  const navigate = useNavigate()
  const sendMessage = useSendMessage()
  const streaming = useChatStore((s) => s.isStreaming)
  const namespace = useUIStore((s) => s.namespace)
  const chatNamespace = useChatStore((s) => s.activeNamespace)
  const pendingPrompt = useRef<string | null>(null)
  useEffect(() => {
    const prompt = pendingPrompt.current
    if (prompt === null || namespace !== DEMO_NAMESPACE || chatNamespace !== DEMO_NAMESPACE) return
    pendingPrompt.current = null
    void sendMessage(prompt)
  }, [namespace, chatNamespace, sendMessage])
  return (
    <div className="space-y-4">
      <div aria-live="polite" className="space-y-3 text-[15px] leading-relaxed text-foreground">
        <p className="whitespace-pre-line">{step.body}</p>
        {step.points && (
          <ul className="list-disc space-y-1.5 pl-5 text-muted-foreground marker:text-foreground">
            {step.points.map((point) => <li key={point}>{point}</li>)}
          </ul>
        )}
      </div>
      {step.prompts && (
        <div className="flex flex-col gap-2">
          {step.prompts.map((prompt) => (
            <Button
              key={prompt}
              variant="outline"
              size="sm"
              className="h-auto justify-start whitespace-normal border-[1.5px] border-foreground bg-transparent px-3 py-2.5 text-left font-medium"
              disabled={streaming}
              onClick={() => {
                void navigate({ to: '/chat' })
                if (namespace === DEMO_NAMESPACE && chatNamespace === DEMO_NAMESPACE) {
                  void sendMessage(prompt)
                } else {
                  pendingPrompt.current = prompt
                  switchToSampleNamespace()
                }
              }}
            >
              {prompt}
            </Button>
          ))}
        </div>
      )}
      <StepSource key={step.title} step={step} />
    </div>
  )
}

const toggleClass = (active: boolean) =>
  cn(
    'h-7 border-[1.5px] border-foreground px-2.5 text-xs',
    active ? 'bg-foreground text-background hover:bg-foreground/90 hover:text-background' : 'bg-transparent',
  )

function StepSource({ step }: { step: TourStep }) {
  const [open, setOpen] = useState<'yaml' | 'cli' | null>(null)
  const { manifest, note, cli } = step
  const toggle = (view: 'yaml' | 'cli') => setOpen(open === view ? null : view)
  if (!note && !manifest && !cli) return null
  return (
    <div className="space-y-4">
      {note && (
        <p className="border-l-[3px] border-border pl-3 text-[13px] leading-normal text-muted-foreground">{note}</p>
      )}
      <div className="flex flex-wrap gap-2">
        {manifest && (
          <Button variant="outline" size="sm" className={toggleClass(open === 'yaml')} aria-expanded={open === 'yaml'} onClick={() => toggle('yaml')}>
            <FileCode className="h-4 w-4" aria-hidden="true" />
            {open === 'yaml' ? 'Hide the YAML' : 'Show the YAML'}
          </Button>
        )}
        {cli && (
          <Button variant="outline" size="sm" className={toggleClass(open === 'cli')} aria-expanded={open === 'cli'} onClick={() => toggle('cli')}>
            <SquareTerminal className="h-4 w-4" aria-hidden="true" />
            {open === 'cli' ? 'Hide the CLI' : 'Show the CLI'}
          </Button>
        )}
      </div>
      {open === 'yaml' && manifest && (
        <SourceBlock label={`${manifest.kind} YAML`} caption={`${manifest.kind} ${manifest.metadata.name}, trimmed to the fields this stop mentions. You declare it with kubectl apply.`}>
          {toYaml(manifest)}
        </SourceBlock>
      )}
      {open === 'cli' && cli && (
        <SourceBlock label="CLI commands" caption="The same from the orka CLI, against a real cluster." wrap>
          {cli.map((line) => (
            <span key={line} className={cn('block pl-[2ch] -indent-[2ch]', line.startsWith('#') && 'text-mute')}>
              {line.split(' ').map((word, index) => (
                <Fragment key={index}>
                  {index > 0 && ' '}
                  <span className="whitespace-nowrap">{word}</span>
                </Fragment>
              ))}
            </span>
          ))}
        </SourceBlock>
      )}
    </div>
  )
}

function SourceBlock({ label, caption, wrap, children }: { label: string; caption: string; wrap?: boolean; children: ReactNode }) {
  return (
    <>
      <p className="text-[13px] leading-snug text-muted-foreground">{caption}</p>
      <pre
        tabIndex={0}
        role="region"
        aria-label={label}
        className={cn(
          'overflow-x-auto rounded-lg border border-border bg-code p-4 font-mono text-[13px] leading-relaxed text-code-foreground',
          wrap && 'whitespace-pre-wrap',
        )}
      >
        {children}
      </pre>
    </>
  )
}

function StepNav() {
  const { step, go, close } = useTour()
  if (step === 0) {
    return (
      <div className="flex flex-wrap justify-end gap-2">
        <Button variant="ghost" size="sm" onClick={close}>Explore on my own</Button>
        <Button size="sm" onClick={() => go(1)}>Start the tour</Button>
      </div>
    )
  }
  const { checkpoint } = TOUR_STEPS[step]
  const last = step === TOUR_STEPS.length - 1
  return (
    <div className="flex justify-between gap-2">
      <Button variant="ghost" size="sm" onClick={() => go(step - 1)}>Back</Button>
      <div className="flex gap-2">
        {checkpoint && <Button variant="ghost" size="sm" onClick={close}>Finish</Button>}
        {last
          ? <Button size="sm" onClick={close}>Finish</Button>
          : <Button size="sm" onClick={() => go(step + 1)}>{checkpoint ? 'Keep going' : 'Next'}</Button>}
      </div>
    </div>
  )
}

function TourRail() {
  const { step, current, close } = useTour()
  return (
    <aside aria-label="Demo tour" className="w-96 shrink-0 overflow-y-auto border-l-2 border-foreground bg-bar px-6 py-7">
      <div key={current.title} className="animate-rise sticky top-0 flex flex-col gap-4">
        <div className="flex items-center justify-between gap-2.5">
          <span className="label-mono text-mute">Demo tour</span>
          <Button variant="ghost" size="icon-sm" onClick={close} aria-label="Close the tour" className="text-mute">
            <X className="h-4 w-4" />
          </Button>
        </div>
        <Progress step={current} />
        <h2 className={cn('font-extrabold tracking-[-0.03em]', step === 0 ? 'text-[32px] leading-[1.05]' : 'text-[28px] leading-[1.1]')}>{current.title}</h2>
        <StepBody step={current} />
        <StepNav />
      </div>
    </aside>
  )
}

function TourSheet() {
  const { current, close } = useTour()
  const { collapsed, setCollapsed } = useTourStore()
  return (
    <aside aria-label="Demo tour" className="shrink-0 border-t-2 border-foreground bg-bar px-4 py-3 md:px-6">
      <div className="mx-auto max-w-3xl">
        <div className="flex items-center gap-2">
          <Compass className="h-4 w-4 shrink-0" aria-hidden="true" />
          <h2 className="min-w-0 flex-1 truncate text-sm font-extrabold tracking-tight">{current.title}</h2>
          <Button
            variant="ghost"
            size="icon-sm"
            onClick={() => setCollapsed(!collapsed)}
            aria-label={collapsed ? 'Expand the tour' : 'Collapse the tour'}
            aria-expanded={!collapsed}
          >
            {collapsed ? <ChevronUp className="h-4 w-4" /> : <ChevronDown className="h-4 w-4" />}
          </Button>
          <Button variant="ghost" size="icon-sm" onClick={close} aria-label="Close the tour">
            <X className="h-4 w-4" />
          </Button>
        </div>
        {!collapsed && (
          <>
            <div key={current.title} className="mt-2 max-h-[45vh] space-y-3 overflow-y-auto">
              <Progress step={current} />
              <StepBody step={current} />
            </div>
            <div className="mt-3">
              <StepNav />
            </div>
          </>
        )}
      </div>
    </aside>
  )
}

export function TourPanel({ slot }: { slot: 'rail' | 'bottom' }) {
  const open = useTourStore((s) => s.open)
  const wide = useMediaQuery(RAIL_MEDIA_QUERY)
  if (!open || (slot === 'rail') !== wide) return null
  return slot === 'rail' ? <TourRail /> : <TourSheet />
}

export function TourLauncher({ collapsed, onSelect }: { collapsed: boolean; onSelect?: () => void }) {
  const start = useTourStore((s) => s.start)
  return (
    <div className="border-t border-border p-3">
      <button
        type="button"
        onClick={() => {
          start()
          onSelect?.()
        }}
        aria-label={collapsed ? 'Take the tour' : undefined}
        title={collapsed ? 'Take the tour' : undefined}
        className={cn(
          'flex h-9 w-full items-center gap-2.5 rounded-md px-2 text-sm font-medium text-muted-foreground transition-colors hover:bg-well hover:text-foreground',
          collapsed && 'justify-center px-2',
        )}
      >
        <Compass className="h-4 w-4 shrink-0" />
        {!collapsed && <span>Take the tour</span>}
      </button>
    </div>
  )
}
