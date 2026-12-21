import { create } from 'zustand'
import { persist } from 'zustand/middleware'

interface NotificationsState {
  readIds: Record<string, string[]>
  inTab: boolean
  desktop: boolean
  markRead: (namespace: string, id: string) => void
  markAllRead: (namespace: string, ids: string[]) => void
  pruneRead: (namespace: string, presentIds: string[]) => void
  setInTab: (inTab: boolean) => void
  setDesktop: (desktop: boolean) => void
}

export const useNotificationsStore = create<NotificationsState>()(
  persist(
    (set, get) => ({
      readIds: {},
      inTab: true,
      desktop: false,
      markRead: (namespace, id) => {
        const current = get().readIds[namespace] ?? []
        if (current.includes(id)) return
        set({ readIds: { ...get().readIds, [namespace]: [...current, id] } })
      },
      markAllRead: (namespace, ids) =>
        set({ readIds: { ...get().readIds, [namespace]: [...new Set([...(get().readIds[namespace] ?? []), ...ids])] } }),
      pruneRead: (namespace, presentIds) => {
        const current = get().readIds[namespace]
        if (!current) return
        const present = new Set(presentIds)
        const kept = current.filter((id) => present.has(id))
        if (kept.length === current.length) return
        const others = Object.fromEntries(Object.entries(get().readIds).filter(([key]) => key !== namespace))
        set({ readIds: kept.length > 0 ? { ...others, [namespace]: kept } : others })
      },
      setInTab: (inTab) => set({ inTab }),
      setDesktop: (desktop) => set({ desktop }),
    }),
    {
      name: 'orka-notifications',
      version: 2,
      migrate: (persisted, version) => {
        const state = (persisted ?? {}) as Partial<Pick<NotificationsState, 'readIds' | 'inTab' | 'desktop'>>
        return {
          inTab: state.inTab ?? true,
          desktop: state.desktop ?? false,
          readIds: version < 2 ? {} : (state.readIds ?? {}),
        }
      },
      partialize: (state) => ({ readIds: state.readIds, inTab: state.inTab, desktop: state.desktop }),
    },
  ),
)
