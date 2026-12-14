import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { Popover as PopoverPrimitive } from 'radix-ui'
import { Bell, Clock, OctagonX, CircleAlert } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import { notificationDetail, notificationTitle, useNotificationAlerts, useNotifications } from '@/hooks/use-notifications'
import { useNotificationsStore } from '@/stores/notifications'
import { timeAgo } from '@/lib/time'
import { cn } from '@/lib/utils'
import type { AttentionItem } from '@/schemas/attention'

const kindIcon = {
  approval: { Icon: Clock, tone: 'text-status-pending', label: 'Approval' },
  failed: { Icon: OctagonX, tone: 'text-status-failed', label: 'Failure' },
} as const

const rowFocus = 'rounded-sm focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring'

function NotificationTarget({ item, className, onOpen, children }: { item: AttentionItem; className?: string; onOpen: () => void; children: React.ReactNode }) {
  if (item.kind === 'approval' && item.approval) {
    return <Link to="/approvals" search={{ review: item.id }} className={className} onClick={onOpen}>{children}</Link>
  }
  if (item.task) {
    return (
      <Link
        to="/tasks/$taskId"
        params={{ taskId: item.task.name }}
        search={{ tab: item.kind === 'approval' ? 'approvals' : undefined }}
        className={className}
        onClick={onOpen}
      >
        {children}
      </Link>
    )
  }
  if (item.monitor) {
    return (
      <Link to="/monitors/$monitorId" params={{ monitorId: item.monitor.name }} className={className} onClick={onOpen}>
        {children}
      </Link>
    )
  }
  return (
    <button type="button" className={cn('text-left', className)} onClick={onOpen}>
      {children}
    </button>
  )
}

function NotificationRow({ item, unread, onOpen }: { item: AttentionItem; unread: boolean; onOpen: () => void }) {
  const kind = kindIcon[item.kind as keyof typeof kindIcon] ?? { Icon: CircleAlert, tone: 'text-muted-foreground', label: 'Attention' }
  const detail = notificationDetail(item)
  return (
    <li className="flex gap-2.5 border-t border-border px-3.5 py-3 hover:bg-bar">
      <span
        aria-hidden="true"
        className={cn('mt-1.5 size-[7px] shrink-0 rounded-full', unread ? 'bg-status-running' : 'bg-transparent')}
      />
      <kind.Icon className={cn('mt-px size-[18px] shrink-0', kind.tone)} aria-hidden="true" />
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <NotificationTarget item={item} onOpen={onOpen} className={cn('flex min-w-0 flex-col gap-1', rowFocus)}>
          <span className="text-sm font-semibold">
            {unread && <span className="sr-only">Unread: </span>}
            {notificationTitle(item)}
          </span>
          {detail && <span className="text-[13px] text-muted-foreground">{detail}</span>}
          <span className="font-mono text-xs text-muted-foreground">{timeAgo(item.since)}</span>
        </NotificationTarget>
        {item.kind === 'approval' && item.task && (
          <div className="pt-1.5">
            <Button asChild size="sm">
              {item.approval ? (
                <Link to="/approvals" search={{ review: item.id }} onClick={onOpen} aria-label={`Review ${item.task.name}`}>Review</Link>
              ) : (
                <Link to="/tasks/$taskId" params={{ taskId: item.task.name }} search={{ tab: 'approvals' }} onClick={onOpen} aria-label={`Review ${item.task.name}`}>Review</Link>
              )}
            </Button>
          </div>
        )}
      </div>
    </li>
  )
}

function AlertSettings() {
  const inTab = useNotificationsStore((s) => s.inTab)
  const desktop = useNotificationsStore((s) => s.desktop)
  const setInTab = useNotificationsStore((s) => s.setInTab)
  const setDesktop = useNotificationsStore((s) => s.setDesktop)
  const [note, setNote] = useState('')

  const toggleDesktop = async (next: boolean) => {
    setNote('')
    if (!next) {
      setDesktop(false)
      return
    }
    if (typeof Notification === 'undefined') {
      setDesktop(false)
      setNote('This browser does not support desktop notifications.')
      return
    }
    let permission = Notification.permission
    if (permission === 'default') {
      try {
        permission = await Notification.requestPermission()
      } catch {
        permission = 'denied'
      }
    }
    if (permission === 'granted') {
      setDesktop(true)
    } else {
      setDesktop(false)
      setNote('Notifications are blocked for this site. Allow them in your browser settings to turn this on.')
    }
  }

  return (
    <div className="flex flex-col gap-3 rounded-b-[inherit] border-t-2 border-foreground bg-bar p-3.5">
      <span className="font-mono text-[11px] font-medium uppercase tracking-[0.08em] text-muted-foreground">
        Tell me when something needs me
      </span>
      <div className="flex items-center gap-2.5 text-[13px]">
        <label htmlFor="notify-in-tab" className="flex flex-1 flex-col">
          <span className="font-semibold">In this tab</span>
          <span className="text-xs text-muted-foreground">A toast, and a count in the tab title</span>
        </label>
        <Switch id="notify-in-tab" checked={inTab} onCheckedChange={setInTab} />
      </div>
      <div className="flex items-center gap-2.5 text-[13px]">
        <label htmlFor="notify-desktop" className="flex flex-1 flex-col">
          <span className="font-semibold">Desktop notifications</span>
          <span className="text-xs text-muted-foreground">From the browser, when this tab is in the background</span>
        </label>
        <Switch id="notify-desktop" checked={desktop} onCheckedChange={toggleDesktop} />
      </div>
      {note && (
        <p role="status" className="text-xs text-status-failed">
          {note}
        </p>
      )}
    </div>
  )
}

export function NotificationsBell() {
  const [open, setOpen] = useState(false)
  const { items, isRead, unreadCount, loaded } = useNotifications()
  const markRead = useNotificationsStore((s) => s.markRead)
  const markAllRead = useNotificationsStore((s) => s.markAllRead)
  useNotificationAlerts(items, loaded, unreadCount)

  const openItem = (id: string) => {
    markRead(id)
    setOpen(false)
  }

  return (
    <PopoverPrimitive.Root open={open} onOpenChange={setOpen} modal>
      <PopoverPrimitive.Trigger asChild>
        <Button
          variant="ghost"
          size="icon"
          className="relative"
          aria-label={unreadCount > 0 ? `Notifications, ${unreadCount} new` : 'Notifications'}
        >
          <Bell className="h-4 w-4" />
          {unreadCount > 0 && (
            <span
              aria-hidden="true"
              className="absolute right-0.5 top-0.5 flex h-3.5 min-w-3.5 items-center justify-center rounded-full border-2 border-bar bg-status-pending px-0.5 font-mono text-[9px] font-bold leading-none text-primary-foreground"
            >
              {unreadCount > 9 ? '9+' : unreadCount}
            </span>
          )}
        </Button>
      </PopoverPrimitive.Trigger>
      <PopoverPrimitive.Portal>
        <PopoverPrimitive.Content
          aria-label="Notifications"
          align="end"
          sideOffset={8}
          collisionPadding={8}
          className="z-50 flex max-h-[calc(100dvh-5rem)] w-[min(25rem,calc(100vw-1rem))] flex-col overflow-hidden rounded-[10px] border border-border bg-popover text-popover-foreground shadow-lg outline-none"
        >
          <div className="flex items-baseline gap-2.5 px-3.5 pb-3 pt-3.5">
            <h2 className="text-lg font-extrabold tracking-tight">Notifications</h2>
            {unreadCount > 0 && <span className="font-mono text-xs font-medium text-status-running">{unreadCount} new</span>}
            <button
              type="button"
              className={cn('ml-auto text-[13px] font-medium underline disabled:no-underline disabled:opacity-50', rowFocus)}
              disabled={unreadCount === 0}
              onClick={() => markAllRead(items.map((item) => item.id))}
            >
              Mark all read
            </button>
          </div>
          <div className="min-h-0 flex-1 overflow-y-auto">
            {items.length === 0 ? (
              <p className="border-t border-border px-3.5 py-6 text-sm text-muted-foreground">Nothing new.</p>
            ) : (
              <ul>
                {items.map((item) => (
                  <NotificationRow key={item.id} item={item} unread={!isRead(item.id)} onOpen={() => openItem(item.id)} />
                ))}
              </ul>
            )}
          </div>
          <AlertSettings />
        </PopoverPrimitive.Content>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  )
}
