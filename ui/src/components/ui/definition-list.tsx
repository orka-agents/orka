import * as React from 'react'

import { cn } from '@/lib/utils'

interface DefinitionListProps {
  items: readonly { term: React.ReactNode; value: React.ReactNode; mono?: boolean }[]
  className?: string
}

export function DefinitionList({ items, className }: DefinitionListProps) {
  return (
    <dl
      data-slot="definition-list"
      className={cn('grid grid-cols-[minmax(110px,auto)_minmax(0,1fr)] gap-x-5 gap-y-2.5 text-sm', className)}
    >
      {items.map((item, index) => (
        <React.Fragment key={index}>
          <dt className="text-muted-foreground">{item.term}</dt>
          <dd className={cn('min-w-0 [overflow-wrap:anywhere]', item.mono && 'font-mono text-[13px] font-medium')}>
            {item.value}
          </dd>
        </React.Fragment>
      ))}
    </dl>
  )
}
