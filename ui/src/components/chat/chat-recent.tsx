import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { ChevronDown, Plus } from 'lucide-react'
import { useSessionListAll } from '@/hooks/use-sessions'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { SessionListItem } from '@/schemas/session'

const MAX_RECENT = 8
const CHAT_SESSION_PREFIX = 'chat-'

function sessionTime(session: SessionListItem): number {
  const ts = Date.parse(session.updatedAt ?? session.createdAt ?? '')
  return Number.isNaN(ts) ? 0 : ts
}

function recentChatSessions(sessions: SessionListItem[] | undefined): SessionListItem[] {
  return (sessions ?? [])
    .filter((s) => s.name.startsWith(CHAT_SESSION_PREFIX))
    .sort((a, b) => sessionTime(b) - sessionTime(a))
    .slice(0, MAX_RECENT)
}

export function ChatRecent({ onNewChat }: { onNewChat: () => void }) {
  const { data } = useSessionListAll()
  const [open, setOpen] = useState(false)
  const recent = recentChatSessions(data?.items)
  if (recent.length === 0) return null

  return (
    <aside aria-label="Conversations" className="shrink-0 border-b border-border md:w-64 md:border-b-0 md:border-r">
      <button
        type="button"
        aria-expanded={open}
        aria-controls="chat-recent-list"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center justify-between px-4 py-2.5 outline-none focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-ring md:hidden"
      >
        <span className="label-mono text-muted-foreground">Recent</span>
        <ChevronDown aria-hidden="true" className={cn('h-4 w-4 transition-transform', open && 'rotate-180')} />
      </button>
      <div id="chat-recent-list" className={cn('flex-col gap-3.5 px-3.5 pb-3 md:flex md:px-3.5 md:py-5', open ? 'flex' : 'hidden')}>
        <button
          type="button"
          onClick={onNewChat}
          className="inline-flex h-[34px] items-center justify-center gap-2 rounded-md border-[1.5px] border-foreground text-[13px] font-semibold outline-none hover:bg-muted focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
        >
          <Plus aria-hidden="true" className="h-4 w-4" /> New chat
        </button>
        <span className="label-mono hidden px-3.5 pt-1.5 text-muted-foreground md:block">Recent</span>
        <ul className="flex flex-col gap-0.5">
          {recent.map((s) => (
            <li key={s.name}>
              <Link
                to="/sessions/$sessionId"
                params={{ sessionId: s.name }}
                className="flex flex-col gap-1 rounded-lg px-3.5 py-3 outline-none hover:bg-muted focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-ring"
              >
                <span className="truncate font-mono text-[13px] font-medium">{s.name}</span>
                <span className="text-xs text-muted-foreground">
                  {s.messageCount ?? '0'} {s.messageCount === '1' ? 'message' : 'messages'} · {timeAgo(s.updatedAt ?? s.createdAt)}
                </span>
                {s.activeTask && (
                  <span className="label-mono text-[11px] font-semibold text-primary">Task running</span>
                )}
              </Link>
            </li>
          ))}
        </ul>
      </div>
    </aside>
  )
}
