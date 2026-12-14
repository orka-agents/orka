import { lazy, Suspense, useEffect, useRef } from 'react'
import { Link, useLocation } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { LayoutDashboard, ListTodo, MessageSquare, Bot, Wrench, Sparkles, Columns3, Shield, Radar, Boxes, RadioTower, PanelLeftClose, PanelLeftOpen, ChartNoAxesCombined, Link2, Inbox } from 'lucide-react'

import { cn } from '@/lib/utils'
import { useUIStore } from '@/stores/ui'
import { useIsMobile } from '@/hooks/use-media-query'
import { useChatConfig } from '@/hooks/use-chat'
import { useNavCounts, type NavCount, type NavCounts } from '@/hooks/use-nav-counts'
import { api, isNotImplementedError } from '@/lib/api-client'
import { Button } from '@/components/ui/button'
import { NamespacePicker } from './namespace-picker'

const HOME_ITEM = { to: '/', label: 'Home', icon: LayoutDashboard } as const

const NAV_GROUPS = [
  {
    label: 'Work',
    items: [
      { to: '/chat', label: 'Chat', icon: Sparkles },
      { to: '/tasks', label: 'Tasks', icon: ListTodo },
      { to: '/kanban', label: 'Board', icon: Columns3 },
      { to: '/approvals', label: 'Approvals', icon: Inbox },
    ],
  },
  {
    label: 'Automate',
    items: [
      { to: '/monitors', label: 'Monitors', icon: Radar },
      { to: '/security', label: 'Security', icon: Shield },
      { to: '/gateways', label: 'Gateways', icon: RadioTower },
    ],
  },
  {
    label: 'Platform',
    items: [
      { to: '/agents', label: 'Agents', icon: Bot },
      { to: '/tools', label: 'Tools', icon: Wrench },
      { to: '/runtimes', label: 'Runtimes', icon: Boxes },
      { to: '/sessions', label: 'Sessions', icon: MessageSquare },
      { to: '/settings/connectors', label: 'Connectors', icon: Link2 },
      { to: '/usage', label: 'Usage', icon: ChartNoAxesCombined },
    ],
  },
] as const

interface NavBadge {
  text: string
  description: string
  tone: 'live' | 'attention' | 'plain'
}

function plainBadge(count: NavCount | null, noun: string): NavBadge | null {
  if (!count) return null
  const text = `${count.count}${count.truncated ? '+' : ''}`
  return { text, description: `${text} ${noun}`, tone: 'plain' }
}

function navBadge(to: string, counts: NavCounts): NavBadge | null {
  switch (to) {
    case '/tasks':
      return counts.liveTasks ? { text: `${counts.liveTasks} live`, description: `${counts.liveTasks} running`, tone: 'live' } : null
    case '/approvals':
      return counts.approvals && counts.approvals.count > 0
        ? { text: String(counts.approvals.count), description: `${counts.approvals.count} pending`, tone: 'attention' }
        : null
    case '/agents':
      return plainBadge(counts.agents, 'total')
    case '/tools':
      return plainBadge(counts.tools, 'total')
    case '/sessions':
      return plainBadge(counts.sessions, 'total')
    default:
      return null
  }
}

const DemoTourLauncher = import.meta.env.MODE === 'demo'
  ? lazy(() => import('@/demo/tour/tour').then((m) => ({ default: m.TourLauncher })))
  : null

export function Sidebar() {
  const location = useLocation()
  const { data: chatConfig, isError: chatConfigUnavailable } = useChatConfig()
  const connectorsProbe = useQuery({
    queryKey: ['connectorsAvailability'],
    queryFn: () => api.get<unknown>('/connectors'),
    enabled: chatConfigUnavailable,
    retry: false,
    staleTime: 60 * 1000,
  })
  const connectorsOff = chatConfig?.connectorsEnabled === false || (chatConfigUnavailable && isNotImplementedError(connectorsProbe.error))
  const groups = NAV_GROUPS.map((group) => ({
    ...group,
    items: group.items.filter((item) => item.to !== '/settings/connectors' || !connectorsOff),
  }))
  const counts = useNavCounts()
  const { sidebarCollapsed: desktopCollapsed, toggleSidebar, mobileSidebarOpen, setMobileSidebarOpen } = useUIStore()
  const isMobile = useIsMobile()

  useEffect(() => {
    if (isMobile) setMobileSidebarOpen(false)
  }, [isMobile, setMobileSidebarOpen])

  const sidebarCollapsed = isMobile ? !mobileSidebarOpen : desktopCollapsed
  const overlayOpen = isMobile && mobileSidebarOpen
  const closeOverlay = () => setMobileSidebarOpen(false)
  const handleToggle = toggleSidebar

  const asideRef = useRef<HTMLElement>(null)
  useEffect(() => {
    if (!overlayOpen) return
    const aside = asideRef.current
    if (!aside) return
    const previouslyFocused = document.activeElement instanceof HTMLElement ? document.activeElement : null
    const focusables = () =>
      Array.from(aside.querySelectorAll<HTMLElement>('a[href], button:not([disabled]), [tabindex]:not([tabindex="-1"])'))
    if (!aside.contains(document.activeElement)) focusables()[0]?.focus()
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault()
        setMobileSidebarOpen(false)
        return
      }
      if (event.key !== 'Tab') return
      const items = focusables()
      if (items.length === 0) return
      const first = items[0]
      const last = items[items.length - 1]
      if (event.shiftKey && document.activeElement === first) {
        event.preventDefault()
        last.focus()
      } else if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault()
        first.focus()
      }
    }
    aside.addEventListener('keydown', onKeyDown)
    return () => {
      aside.removeEventListener('keydown', onKeyDown)
      if (previouslyFocused && previouslyFocused.isConnected) previouslyFocused.focus()
    }
  }, [overlayOpen, setMobileSidebarOpen])

  if (isMobile && !mobileSidebarOpen) return null

  const renderItem = ({ to, label, icon: Icon }: { to: string; label: string; icon: typeof LayoutDashboard }) => {
    const badge = navBadge(to, counts)
    const showBadge = badge !== null && !sidebarCollapsed
    const isActive = to === '/' ? location.pathname === '/' : location.pathname.startsWith(to)
    return (
      <Link
        key={to}
        to={to}
        aria-current={isActive ? 'page' : undefined}
        aria-label={showBadge ? `${label}, ${badge.description}` : sidebarCollapsed ? label : undefined}
        title={sidebarCollapsed ? label : undefined}
        onClick={() => { if (overlayOpen) closeOverlay() }}
        className={cn(
          'relative flex h-9 items-center gap-2.5 rounded-md px-2 text-sm transition-colors',
          isActive
            ? 'bg-well font-bold text-foreground'
            : 'font-medium text-muted-foreground hover:bg-well hover:text-foreground',
          sidebarCollapsed && 'justify-center px-2'
        )}
      >
        <Icon className="h-4 w-4 shrink-0" />
        {!sidebarCollapsed && <span>{label}</span>}
        {showBadge && (
          <span
            aria-hidden="true"
            className={cn(
              'ml-auto font-mono text-xs font-medium',
              badge.tone === 'live' && 'text-status-running',
              badge.tone === 'attention' && 'inline-flex h-[18px] min-w-[18px] items-center justify-center rounded-full bg-status-pending px-1.5 font-bold text-background',
            )}
          >
            {badge.text}
          </span>
        )}
      </Link>
    )
  }

  return (
    <>
    {overlayOpen && (
      <div
        className="fixed inset-0 z-30 bg-black/40 md:hidden"
        aria-hidden="true"
        data-testid="sidebar-backdrop"
        onClick={closeOverlay}
      />
    )}
    <aside
      ref={asideRef}
      role={overlayOpen ? 'dialog' : undefined}
      aria-modal={overlayOpen ? true : undefined}
      aria-label={overlayOpen ? 'Navigation' : undefined}
      className={cn(
        'relative flex shrink-0 flex-col border-r border-border bg-bar transition-all duration-200',
        sidebarCollapsed ? 'w-16' : 'w-64 max-md:fixed max-md:inset-y-0 max-md:left-0 max-md:z-40 max-md:shadow-xl',
      )}
    >
      <nav aria-label="Main" className="flex min-h-0 flex-1 flex-col gap-0.5 overflow-y-auto p-3">
        {renderItem(HOME_ITEM)}
        {groups.map((group) => (
          <div key={group.label} className={cn('flex flex-col gap-0.5', sidebarCollapsed && 'mt-2 border-t border-border pt-2')}>
            {!sidebarCollapsed && (
              <span className="label-mono px-2 pb-1 pt-3.5 text-muted-foreground">{group.label}</span>
            )}
            {group.items.map(renderItem)}
          </div>
        ))}
      </nav>
      {DemoTourLauncher && (
        <Suspense fallback={null}>
          <DemoTourLauncher collapsed={sidebarCollapsed} onSelect={() => { if (overlayOpen) closeOverlay() }} />
        </Suspense>
      )}
      <div className="border-t border-border p-3">
        <NamespacePicker compact={sidebarCollapsed} taskCount={counts.tasks} />
      </div>
      {!isMobile && (
        <div className="border-t border-border p-3">
          <Button
            variant="ghost"
            size="icon"
            onClick={handleToggle}
            aria-label={sidebarCollapsed ? 'Expand sidebar' : 'Collapse sidebar'}
            className={cn('h-8 w-8', sidebarCollapsed && 'mx-auto')}
          >
            {sidebarCollapsed ? (
              <PanelLeftOpen className="h-4 w-4" />
            ) : (
              <PanelLeftClose className="h-4 w-4" />
            )}
          </Button>
        </div>
      )}
    </aside>
    </>
  )
}
