import { useEffect, useRef, useState } from 'react'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { cn } from '@/lib/utils'
import { namespaceOptions, useUIStore } from '@/stores/ui'
import { isKubernetesNamespace } from '@/lib/connectors'

const OTHER_NAMESPACE = '__other__'

export function NamespacePicker({ compact = false, taskCount = null }: { compact?: boolean; taskCount?: { count: number; truncated: boolean } | null }) {
  const namespace = useUIStore((s) => s.namespace)
  const recentNamespaces = useUIStore((s) => s.recentNamespaces)
  const callerNamespace = useUIStore((s) => s.callerNamespace)
  const setNamespace = useUIStore((s) => s.setNamespace)
  const [typing, setTyping] = useState(false)
  const [draft, setDraft] = useState('')
  const triggerRef = useRef<HTMLButtonElement>(null)
  const focusTriggerOnReturn = useRef(false)
  const typed = draft.trim()
  const invalid = typed !== '' && !isKubernetesNamespace(typed)

  useEffect(() => {
    if (typing || !focusTriggerOnReturn.current) return
    focusTriggerOnReturn.current = false
    triggerRef.current?.focus()
  }, [typing])

  const stopTyping = (focusTrigger: boolean) => {
    focusTriggerOnReturn.current = focusTrigger
    setTyping(false)
    setDraft('')
  }

  if (typing) {
    return (
      <form
        className={cn('relative flex items-center gap-2', compact && 'absolute bottom-2 left-full z-50 ml-2')}
        onSubmit={(event) => {
          event.preventDefault()
          if (!isKubernetesNamespace(typed)) return
          setNamespace(typed)
          stopTyping(true)
        }}
      >
        <Input
          autoFocus
          className="w-48 bg-card"
          aria-label="Namespace name"
          aria-invalid={invalid}
          aria-describedby={invalid ? 'namespace-name-error' : undefined}
          placeholder="Type a namespace"
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          value={draft}
          onChange={(event) => setDraft(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === 'Escape') stopTyping(true)
          }}
          onBlur={() => {
            if (typed === '') stopTyping(false)
          }}
        />
        {invalid && (
          <span
            id="namespace-name-error"
            role="alert"
            className="absolute left-0 top-full mt-1 whitespace-nowrap rounded-md border border-border bg-card px-2 py-1 text-xs text-destructive shadow-sm sm:static sm:mt-0 sm:border-0 sm:bg-transparent sm:p-0 sm:shadow-none"
          >
            Use a lowercase DNS-1123 label
          </span>
        )}
      </form>
    )
  }

  return (
    <Select
      value={namespace}
      onValueChange={(value) => (value === OTHER_NAMESPACE ? setTyping(true) : setNamespace(value))}
    >
      <SelectTrigger
        ref={triggerRef}
        aria-label="Namespace"
        className={cn(
          'h-auto w-full rounded-lg bg-card px-3 py-2.5 text-left',
          compact && 'size-10 justify-center p-0 [&>svg]:hidden',
        )}
      >
        {compact ? (
          <>
            <span aria-hidden="true" className="size-2 shrink-0 rounded-full bg-status-succeeded" />
            <span className="sr-only"><SelectValue placeholder="Namespace" /></span>
          </>
        ) : (
          <span className="flex min-w-0 flex-1 flex-col gap-0.5">
            <span className="flex items-center gap-2 font-mono text-[13px] font-semibold">
              <span aria-hidden="true" className="size-2 shrink-0 rounded-full bg-status-succeeded" />
              <SelectValue placeholder="Namespace" />
            </span>
            <span className="text-xs text-muted-foreground">
              {taskCount ? `Namespace · ${taskCount.count}${taskCount.truncated ? '+' : ''} ${taskCount.count === 1 && !taskCount.truncated ? 'task' : 'tasks'}` : 'Namespace'}
            </span>
          </span>
        )}
      </SelectTrigger>
      <SelectContent>
        {namespaceOptions({ namespace, recentNamespaces, callerNamespace }).map((option) => (
          <SelectItem key={option} value={option}>{option}</SelectItem>
        ))}
        <SelectItem value={OTHER_NAMESPACE}>Other namespace…</SelectItem>
      </SelectContent>
    </Select>
  )
}
