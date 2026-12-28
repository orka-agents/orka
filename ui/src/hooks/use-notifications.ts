import { useEffect, useMemo, useRef } from 'react'
import { useAppNavigate } from '@/hooks/use-app-navigate'
import { toast } from 'sonner'
import { useAttention } from '@/hooks/use-attention'
import { useUIStore } from '@/stores/ui'
import { useNotificationsStore } from '@/stores/notifications'
import type { AttentionItem } from '@/schemas/attention'

export const notificationsLimit = 20

const titlePrefix = /^\(\d+\) /

export function notificationTitle(item: AttentionItem): string {
  const subject = item.task?.name ?? item.monitor?.name
  if (item.kind === 'approval' && subject) return `${subject} is waiting for your approval`
  if (item.kind === 'failed' && subject) return `${subject} failed`
  return item.summary
}

export function notificationDetail(item: AttentionItem): string | undefined {
  const detail = item.kind === 'approval' || item.kind === 'failed' ? (item.reason || item.summary) : item.reason
  return detail && detail !== notificationTitle(item) ? detail : undefined
}

export function sortNewestFirst(items: AttentionItem[]): AttentionItem[] {
  const time = (item: AttentionItem) => {
    const ms = new Date(item.since).getTime()
    return Number.isNaN(ms) ? 0 : ms
  }
  return [...items].sort((a, b) => time(b) - time(a))
}

export function useNotifications() {
  const query = useAttention(notificationsLimit, 30000)
  const namespace = useUIStore((s) => s.namespace)
  const namespaceReadIds = useNotificationsStore((s) => s.readIds[namespace])
  const markReadInStore = useNotificationsStore((s) => s.markRead)
  const markAllReadInStore = useNotificationsStore((s) => s.markAllRead)
  const pruneRead = useNotificationsStore((s) => s.pruneRead)
  const data = query.data

  const items = useMemo(() => sortNewestFirst(data?.items ?? []), [data])
  const read = useMemo(() => new Set(namespaceReadIds ?? []), [namespaceReadIds])
  const unreadCount = items.filter((item) => !read.has(item.id)).length

  useEffect(() => {
    if (data && !data.incomplete && !data.metadata?.continue && data.total <= data.items.length) {
      pruneRead(namespace, data.items.map((item) => item.id))
    }
  }, [data, namespace, pruneRead])

  return {
    items,
    isRead: (id: string) => read.has(id),
    markRead: (id: string) => markReadInStore(namespace, id),
    markAllRead: () => markAllReadInStore(namespace, items.map((item) => item.id)),
    unreadCount,
    loaded: Boolean(data),
    error: query.error,
    sources: data?.sources,
    incomplete: Boolean(data?.incomplete),
    incompleteReasons: data?.incompleteReasons,
  }
}

export function useNotificationAlerts(items: AttentionItem[], loaded: boolean, unreadCount: number) {
  const navigate = useAppNavigate()
  const namespace = useUIStore((s) => s.namespace)
  const inTab = useNotificationsStore((s) => s.inTab)
  const desktop = useNotificationsStore((s) => s.desktop)
  const seen = useRef<Set<string> | null>(null)
  const seenNamespace = useRef(namespace)

  useEffect(() => {
    if (!loaded) return
    if (seenNamespace.current !== namespace) {
      seenNamespace.current = namespace
      seen.current = null
    }
    if (seen.current === null) {
      seen.current = new Set(items.map((item) => item.id))
      return
    }
    const previous = seen.current
    const fresh = items.filter((item) => !previous.has(item.id))
    for (const item of fresh) previous.add(item.id)
    for (const item of fresh) {
      if (item.kind !== 'approval' || !item.task) continue
      const taskName = item.task.name
      const open = () => {
        if (item.approval) {
          void navigate({ to: '/approvals', search: { review: item.id } })
        } else {
          void navigate({ to: '/tasks/$taskId', params: { taskId: taskName }, search: { tab: 'approvals' } })
        }
      }
      const title = notificationTitle(item)
      const detail = notificationDetail(item)
      if (inTab) toast(title, { description: detail, action: { label: 'Review', onClick: open } })
      if (desktop && typeof Notification !== 'undefined' && Notification.permission === 'granted' && document.hidden) {
        const notice = new Notification(title, { body: detail, tag: item.id })
        notice.onclick = () => {
          window.focus()
          open()
          notice.close()
        }
      }
    }
  }, [items, loaded, namespace, inTab, desktop, navigate])

  useEffect(() => {
    if (!inTab || unreadCount === 0) return
    const prefix = `(${unreadCount}) `
    const apply = () => {
      const next = prefix + document.title.replace(titlePrefix, '')
      if (document.title !== next) document.title = next
    }
    apply()
    const observer = new MutationObserver(apply)
    observer.observe(document.head, { childList: true, subtree: true, characterData: true })
    return () => {
      observer.disconnect()
      document.title = document.title.replace(titlePrefix, '')
    }
  }, [inTab, unreadCount])
}
