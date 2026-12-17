import * as React from 'react'

import { cn } from '@/lib/utils'

interface SectionHeaderProps {
  title: string
  count?: React.ReactNode
  caption?: React.ReactNode
  className?: string
}

export function SectionHeader({ title, count, caption, className }: SectionHeaderProps) {
  return (
    <div
      data-slot="section-header"
      className={cn('flex flex-wrap items-baseline gap-x-2.5 gap-y-1 border-b-2 border-foreground pb-2.5', className)}
    >
      <h2 className="text-[22px] font-extrabold tracking-[-0.02em]">{title}</h2>
      {count !== undefined && count !== null && count !== '' && (
        <span className="font-mono text-[13px] text-muted-foreground">{count}</span>
      )}
      {caption && <span className="ml-auto text-[13px] text-muted-foreground max-sm:basis-full">{caption}</span>}
    </div>
  )
}
