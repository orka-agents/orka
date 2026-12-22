import type { LucideIcon } from 'lucide-react'
import { cn } from '@/lib/utils'

interface EmptyStateProps {
  icon?: LucideIcon
  headline: string
  hint?: string
  action?: React.ReactNode
  className?: string
  tone?: 'default' | 'error' | 'warning'
}

export function EmptyState({
  icon: Icon,
  headline,
  hint,
  action,
  className,
  tone = 'default',
}: EmptyStateProps) {
  return (
    <div
      className={cn(
        'flex flex-col items-center justify-center gap-3 rounded-xl border-[1.5px] border-dashed px-6 py-12 text-center',
        tone === 'error' && 'border-destructive',
        tone === 'warning' && 'border-status-pending',
        className,
      )}
    >
      {Icon && (
        <div className={cn('p-1 text-muted-foreground', tone === 'error' && 'text-destructive', tone === 'warning' && 'text-status-pending')}>
          <Icon className="size-6" aria-hidden="true" />
        </div>
      )}
      <div className="space-y-1">
        <p className="text-sm font-bold text-foreground">{headline}</p>
        {hint && <p className="max-w-sm text-sm text-muted-foreground">{hint}</p>}
      </div>
      {action && <div className="mt-1">{action}</div>}
    </div>
  )
}
