import { Fragment, useEffect, useMemo, useState, type ReactNode } from 'react'
import { toast } from 'sonner'
import { Copy } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { SectionHeader } from '@/components/ui/section-header'
import { Skeleton } from '@/components/ui/skeleton'
import { displayedTaskResource } from '@/lib/task-resource'
import type { Task } from '@/schemas/task'

const TOKEN = {
  key: 'text-code-foreground',
  string: 'text-status-succeeded',
  number: 'text-status-pending',
  literal: 'text-type-ai',
  punctuation: 'text-code-foreground/60',
}

const KEY_LINE = /^(\s*)(- )?("(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^\s#'"-][^:#]*?|-[^\s:#][^:#]*?):(?=\s|$)(.*)$/
const LIST_ITEM = /^(\s*)- (.*)$/
const BLOCK_INDICATOR = /^[|>](?:[1-9][-+]?|[-+][1-9]?)?$/

function valueToken(value: string): keyof typeof TOKEN {
  if (/^(null|~|true|false)$/.test(value)) return 'literal'
  if (/^-?\d+(\.\d+)?([eE][-+]?\d+)?$/.test(value)) return 'number'
  if (BLOCK_INDICATOR.test(value) || value === '[]' || value === '{}') return 'punctuation'
  return 'string'
}

function Value({ text }: { text: string }) {
  const value = text.trim()
  if (!value) return <>{text}</>
  const lead = text.slice(0, text.indexOf(value))
  return <>{lead}<span className={TOKEN[valueToken(value)]}>{value}</span></>
}

function highlightYaml(text: string): ReactNode[] {
  let blockIndent: number | null = null
  const lines = text.split('\n')
  return lines.map((line, index) => {
    const indent = line.length - line.trimStart().length
    let content: ReactNode
    if (blockIndent !== null && (line.trim() === '' || indent > blockIndent)) {
      content = <span className={TOKEN.string}>{line}</span>
    } else {
      blockIndent = null
      const keyed = KEY_LINE.exec(line)
      const item = keyed ? null : LIST_ITEM.exec(line)
      if (keyed) {
        const [, space, dash, key, rest] = keyed
        if (BLOCK_INDICATOR.test(rest.trim())) blockIndent = space.length + (dash ? 2 : 0)
        content = (
          <>
            {space}
            {dash && <span className={TOKEN.punctuation}>{dash}</span>}
            <span className={TOKEN.key}>{key}</span>
            <span className={TOKEN.punctuation}>:</span>
            <Value text={rest} />
          </>
        )
      } else if (item) {
        const [, space, rest] = item
        content = <>{space}<span className={TOKEN.punctuation}>- </span><Value text={rest} /></>
      } else {
        content = <span className={TOKEN.string}>{line}</span>
      }
    }
    return <Fragment key={index}>{content}{index < lines.length - 1 && '\n'}</Fragment>
  })
}

type Stringify = (value: unknown) => string

const loadYaml = () => import('yaml').then((yaml): Stringify => yaml.stringify)

export function TaskYaml({ task, load = loadYaml }: { task: Task; load?: () => Promise<Stringify> }) {
  const [stringify, setStringify] = useState<Stringify | null>(null)
  const [failed, setFailed] = useState(false)
  const [attempt, setAttempt] = useState(0)
  useEffect(() => {
    let mounted = true
    load().then(
      (loaded) => {
        if (mounted) setStringify(() => loaded)
      },
      () => {
        if (mounted) setFailed(true)
      },
    )
    return () => {
      mounted = false
    }
  }, [load, attempt])
  const text = useMemo(() => stringify?.(displayedTaskResource(task)) ?? null, [stringify, task])

  const copy = () => {
    if (!text) return
    if (!navigator.clipboard?.writeText) {
      toast.error('Copying needs HTTPS or localhost. Select the YAML and copy it by hand.')
      return
    }
    void navigator.clipboard
      .writeText(text)
      .then(() => toast.success('Copied the Task YAML'))
      .catch(() => toast.error('Failed to copy to clipboard'))
  }

  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <SectionHeader title="Task resource" className="min-w-0 flex-1" />
        <Button variant="outline" size="sm" onClick={copy} disabled={!text}>
          <Copy className="h-4 w-4" aria-hidden="true" /> Copy
        </Button>
      </div>
      <div className="space-y-3">
        <p className="text-[13px] text-muted-foreground">
          Credentials show as (hidden): environment values, the credential parts of URLs, and any label, annotation or text that looks like it holds one. kubectl&apos;s annotations, which can embed the whole spec, are left out.
        </p>
        {failed ? (
          <div role="alert" className="flex flex-wrap items-center justify-between gap-3 rounded-lg border-2 border-destructive/40 p-3 text-sm">
            <span>The YAML view could not load. Check your connection and try again.</span>
            <Button
              variant="outline"
              size="sm"
              onClick={() => {
                setFailed(false)
                setAttempt((n) => n + 1)
              }}
            >
              Retry
            </Button>
          </div>
        ) : text === null ? (
          <Skeleton className="h-64 w-full" />
        ) : (
          <pre
            tabIndex={0}
            role="region"
            aria-label="Task YAML"
            className="overflow-x-auto rounded-lg bg-code p-5 font-mono text-[13px] leading-[1.65] text-code-foreground"
          >
            {highlightYaml(text.trimEnd())}
          </pre>
        )}
      </div>
    </section>
  )
}
