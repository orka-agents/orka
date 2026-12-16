import * as React from 'react'

import { cn } from '@/lib/utils'

export function Page({ className, ...props }: React.ComponentProps<'div'>) {
  return (
    <div
      data-slot="page"
      className={cn(
        'mx-auto flex w-full max-w-[1120px] min-w-0 flex-col gap-8 px-0 pt-2 pb-10 min-[700px]:px-3 min-[700px]:pt-3 min-[700px]:pb-14',
        className,
      )}
      {...props}
    />
  )
}
