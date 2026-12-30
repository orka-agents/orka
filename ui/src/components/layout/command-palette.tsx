import { useCallback, useEffect, useId, useMemo, useState } from 'react'
import { Search } from 'lucide-react'
import { Dialog, DialogContent, DialogDescription, DialogTitle } from '@/components/ui/dialog'
import { useCommandItems } from '@/hooks/use-command-items'
import { cn } from '@/lib/utils'

function PaletteBody({ onClose }: { onClose: () => void }) {
  const [query, setQuery] = useState('')
  const [active, setActive] = useState(0)
  const baseId = useId()
  const groups = useCommandItems(query, onClose)

  const flat = useMemo(() => groups.flatMap((group) => group.items), [groups])
  const visibleGroups = groups.filter((group) => group.items.length > 0)
  const anyTruncated = groups.filter((group) => group.truncatedNote)
  const activeIndex = Math.min(active, Math.max(flat.length - 1, 0))
  const optionId = (id: string) => `${baseId}-${id}`
  const activeItem = flat[activeIndex]

  useEffect(() => {
    if (!activeItem) return
    document.getElementById(`${baseId}-${activeItem.id}`)?.scrollIntoView?.({ block: 'nearest' })
  }, [activeItem, baseId])

  const trimmed = query.trim()
  const problems = groups.flatMap((group) => group.problem ?? [])
  const finishedText = problems.length > 0 ? `The search for “${trimmed}” is incomplete` : `No matches for “${trimmed}”`
  const emptyText = groups.some((group) => group.pending) ? 'Searching…' : finishedText
  const count = flat.length === 0 ? emptyText : `${flat.length} ${flat.length === 1 ? 'result' : 'results'}`
  const status = [count, ...problems].join('. ')

  const onKeyDown = (event: React.KeyboardEvent<HTMLInputElement>) => {
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      if (flat.length > 0) setActive((activeIndex + 1) % flat.length)
    } else if (event.key === 'ArrowUp') {
      event.preventDefault()
      if (flat.length > 0) setActive((activeIndex - 1 + flat.length) % flat.length)
    } else if (event.key === 'Enter') {
      event.preventDefault()
      activeItem?.onSelect()
    }
  }

  return (
    <>
      <div className="flex items-center gap-2 border-b border-border px-4">
        <Search className="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        <input
          role="combobox"
          aria-label="Search tasks, agents and commands"
          aria-expanded="true"
          aria-controls={`${baseId}-list`}
          aria-activedescendant={activeItem ? optionId(activeItem.id) : undefined}
          aria-autocomplete="list"
          autoComplete="off"
          spellCheck={false}
          placeholder="Search tasks, agents and commands"
          value={query}
          onChange={(event) => {
            setQuery(event.target.value)
            setActive(0)
          }}
          onKeyDown={onKeyDown}
          className="h-12 min-w-0 flex-1 bg-transparent text-sm text-foreground outline-none placeholder:text-muted-foreground"
        />
      </div>
      <div className="max-h-[min(24rem,60vh)] overflow-y-auto">
        <div id={`${baseId}-list`} role="listbox" aria-label={trimmed ? 'Results' : 'Commands'}>
          {visibleGroups.map((group) => {
            const headingId = `${baseId}-group-${group.label}`
            return (
              <div key={group.label} role="group" aria-labelledby={headingId}>
                <div id={headingId} className="px-4 pt-3 pb-1 font-mono text-xs font-medium uppercase tracking-wider text-muted-foreground">
                  {group.label}
                </div>
                {group.items.map((item) => {
                  const selected = item === activeItem
                  return (
                    <div
                      key={item.id}
                      id={optionId(item.id)}
                      role="option"
                      aria-selected={selected}
                      onMouseDown={(event) => event.preventDefault()}
                      onMouseMove={() => setActive(flat.indexOf(item))}
                      onClick={item.onSelect}
                      className={cn(
                        'flex items-center justify-between gap-3 border-t border-border px-4 py-2 text-sm first:border-t-0',
                        selected && 'bg-well',
                      )}
                    >
                      <span className="min-w-0 truncate">{item.label}</span>
                      {item.hint && <span className="shrink-0 font-mono text-xs text-muted-foreground">{item.hint}</span>}
                    </div>
                  )
                })}
                {group.truncatedNote && <p className="px-4 pb-2 text-xs text-muted-foreground">{group.truncatedNote}</p>}
              </div>
            )
          })}
        </div>
        {flat.length === 0 && (
          <div className="px-4 py-6 text-center text-sm text-muted-foreground">
            <p>{emptyText}</p>
            {anyTruncated.map((group) => (
              <p key={group.label} className="mt-1 text-xs">{group.truncatedNote}</p>
            ))}
          </div>
        )}
        {problems.map((problem) => (
          <p key={problem} className="border-t border-border px-4 py-2 text-xs text-status-failed">{problem}</p>
        ))}
      </div>
      <div role="status" aria-live="polite" className="sr-only">{status}</div>
    </>
  )
}

export function CommandPalette({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const close = useCallback(() => onOpenChange(false), [onOpenChange])
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        showCloseButton={false}
        className="top-[15%] translate-y-0 gap-0 overflow-hidden p-0 sm:max-w-xl"
      >
        <DialogTitle className="sr-only">Search tasks, agents and commands</DialogTitle>
        <DialogDescription className="sr-only">
          Type to search, use the arrow keys to move and Enter to open a result.
        </DialogDescription>
        <PaletteBody onClose={close} />
      </DialogContent>
    </Dialog>
  )
}
