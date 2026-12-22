import { cn } from '@/lib/utils'
import { useDocumentTitle } from '@/hooks/use-document-title'

interface PageHeaderProps {
  title: string
  description?: string
  eyebrow?: string
  action?: React.ReactNode
  breadcrumb?: React.ReactNode
  meta?: React.ReactNode
  mono?: boolean
  className?: string
}

export function PageHeader({
  title,
  description,
  eyebrow,
  action,
  breadcrumb,
  meta,
  mono = false,
  className,
}: PageHeaderProps) {
  useDocumentTitle(title)
  return (
    <div
      className={cn(
        'flex min-w-0 flex-col gap-3 sm:flex-row sm:items-end sm:justify-between sm:gap-4',
        className,
      )}
    >
      <div className="flex min-w-0 flex-1 flex-col gap-2.5">
        {breadcrumb && (
          <div className="flex items-center gap-2 text-[13px] text-muted-foreground">
            {breadcrumb}
          </div>
        )}
        {eyebrow && (
          <p className="label-mono text-muted-foreground">{eyebrow}</p>
        )}
        <h1
          className={cn(
            'break-words',
            mono
              ? 'font-mono text-[30px] leading-[1.1] font-bold tracking-[-0.02em] [overflow-wrap:anywhere]'
              : 'text-[40px] leading-none font-extrabold tracking-[-0.04em]',
          )}
        >
          {title}
        </h1>
        {description && (
          <p className="max-w-[62ch] text-[15px] leading-normal text-muted-foreground">{description}</p>
        )}
        {meta && (
          <div className="flex flex-wrap items-center gap-x-4 gap-y-2 text-[13px] text-muted-foreground">
            {meta}
          </div>
        )}
      </div>
      {action && <div className="flex shrink-0 flex-wrap items-center gap-2">{action}</div>}
    </div>
  )
}
