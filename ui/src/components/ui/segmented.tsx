import * as React from 'react'

import { cn } from '@/lib/utils'

function segmentedItemClass(active: boolean) {
  return cn(
    'h-[34px] cursor-pointer rounded-md border px-4 text-sm transition-colors outline-none focus-visible:ring-2 focus-visible:ring-ring',
    active
      ? 'border-border bg-background font-semibold text-foreground'
      : 'border-transparent bg-transparent font-medium text-muted-foreground hover:text-foreground',
  )
}

interface SegmentedProps<T extends string> {
  label: string
  value: T
  options: readonly { value: T; label: string }[]
  onChange: (value: T) => void
  className?: string
}

export function Segmented<T extends string>({ label, value, options, onChange, className }: SegmentedProps<T>) {
  const refs = React.useRef<(HTMLButtonElement | null)[]>([])

  function move(from: number, step: number) {
    const next = (from + step + options.length) % options.length
    onChange(options[next].value)
    refs.current[next]?.focus()
  }

  function onKeyDown(event: React.KeyboardEvent, index: number) {
    if (event.key === 'ArrowRight' || event.key === 'ArrowDown') {
      event.preventDefault()
      move(index, 1)
    } else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') {
      event.preventDefault()
      move(index, -1)
    }
  }

  const selected = options.findIndex((o) => o.value === value)

  return (
    <div
      role="radiogroup"
      aria-label={label}
      className={cn('inline-flex flex-wrap gap-0.5 rounded-lg bg-well p-[3px]', className)}
    >
      {options.map((option, index) => {
        const active = index === selected
        return (
          <button
            key={option.value}
            ref={(el) => {
              refs.current[index] = el
            }}
            type="button"
            role="radio"
            aria-checked={active}
            tabIndex={active || (selected < 0 && index === 0) ? 0 : -1}
            onClick={() => onChange(option.value)}
            onKeyDown={(event) => onKeyDown(event, index)}
            className={segmentedItemClass(active)}
          >
            {option.label}
          </button>
        )
      })}
    </div>
  )
}
