import { cn } from '@/lib/utils'

interface ViewSwitchProps<T extends string> {
  label: string
  value: T
  options: readonly { value: T; label: string }[]
  onChange: (value: T) => void
}

export function ViewSwitch<T extends string>({ label, value, options, onChange }: ViewSwitchProps<T>) {
  return (
    <div role="group" aria-label={label} className="inline-flex flex-wrap gap-0.5 rounded-lg bg-well p-[3px]">
      {options.map((option) => {
        const active = value === option.value
        return (
          <button
            key={option.value}
            type="button"
            aria-pressed={active}
            onClick={() => onChange(option.value)}
            className={cn(
              'h-[34px] cursor-pointer rounded-md border px-4 text-sm transition-colors outline-none focus-visible:ring-2 focus-visible:ring-ring',
              active
                ? 'border-border bg-background font-semibold text-foreground'
                : 'border-transparent bg-transparent font-medium text-muted-foreground hover:text-foreground',
            )}
          >
            {option.label}
          </button>
        )
      })}
    </div>
  )
}
