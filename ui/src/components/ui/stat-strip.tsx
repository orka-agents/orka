import * as React from 'react'

import { cn } from '@/lib/utils'

type StatTone = 'default' | 'pending' | 'running' | 'succeeded' | 'failed'

const toneClass: Record<StatTone, string> = {
  default: 'text-foreground',
  pending: 'text-status-pending',
  running: 'text-status-running',
  succeeded: 'text-status-succeeded',
  failed: 'text-status-failed',
}

export function StatStrip({ className, ...props }: React.ComponentProps<'div'>) {
  return (
    <div
      data-slot="stat-strip"
      className={cn('flex flex-wrap overflow-hidden rounded-[10px] border border-l-0 border-border bg-bar', className)}
      {...props}
    />
  )
}

interface StatProps {
  value: React.ReactNode
  label: string
  note?: React.ReactNode
  tone?: StatTone
  className?: string
}

export function Stat({ value, label, note, tone = 'default', className }: StatProps) {
  return (
    <div
      data-slot="stat"
      className={cn('flex flex-[1_1_118px] flex-col gap-1.5 border-l border-border px-5 py-[18px]', className)}
    >
      <span className={cn('text-[40px] leading-none font-extrabold tracking-[-0.04em]', toneClass[tone])}>{value}</span>
      <span className="label-mono text-muted-foreground">{label}</span>
      {note && <span className="text-[13px] text-muted-foreground">{note}</span>}
    </div>
  )
}
