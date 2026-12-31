import { Link, useLocation } from '@tanstack/react-router'
import { Bot, Inbox, LayoutDashboard, ListTodo, Sparkles } from 'lucide-react'
import { cn } from '@/lib/utils'
import { usePendingApprovals } from '@/hooks/use-attention'

const TABS = [
  { to: '/', label: 'Home', icon: LayoutDashboard },
  { to: '/tasks', label: 'Tasks', icon: ListTodo },
  { to: '/approvals', label: 'Approvals', icon: Inbox },
  { to: '/chat', label: 'Chat', icon: Sparkles },
  { to: '/agents', label: 'Agents', icon: Bot },
] as const

function useApprovalCount() {
  const { data, isLoading, isError } = usePendingApprovals()
  if (isLoading || isError || !data) return 0
  const first = data.pages[0]
  const loaded = new Set(data.pages.flatMap((page) => page.items.map((item) => item.id))).size
  return Math.max(first?.total ?? 0, loaded)
}

export function TabBar() {
  const pathname = useLocation().pathname
  const count = useApprovalCount()
  return (
    <nav
      aria-label="Quick navigation"
      className="fixed inset-x-0 bottom-0 z-30 flex border-t border-border bg-bar pb-[env(safe-area-inset-bottom)]"
    >
      {TABS.map(({ to, label, icon: Icon }) => {
        const active = to === '/' ? pathname === '/' : pathname.startsWith(to)
        const pending = to === '/approvals' && count > 0
        return (
          <Link
            key={to}
            to={to}
            aria-current={active ? 'page' : undefined}
            className={cn(
              'relative flex flex-1 flex-col items-center gap-[3px] pt-2 pb-2.5 text-[11px] focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring',
              active ? 'font-bold text-foreground' : 'font-medium text-muted-foreground',
            )}
          >
            <Icon className="h-5 w-5" aria-hidden="true" />
            {label}
            {pending && (
              <>
                <span
                  aria-hidden="true"
                  className="absolute left-1/2 top-1 ml-1.5 h-4 min-w-4 rounded-full bg-status-pending px-1 text-center font-mono text-[10px] font-bold leading-4 text-primary-foreground"
                >
                  {count > 99 ? '99+' : count}
                </span>
                <span className="sr-only">{count} pending</span>
              </>
            )}
          </Link>
        )
      })}
    </nav>
  )
}
