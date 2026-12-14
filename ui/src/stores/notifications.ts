import { create } from 'zustand'
import { persist } from 'zustand/middleware'

interface NotificationsState {
  readIds: string[]
  inTab: boolean
  desktop: boolean
  markRead: (id: string) => void
  markAllRead: (ids: string[]) => void
  pruneRead: (presentIds: string[]) => void
  setInTab: (inTab: boolean) => void
  setDesktop: (desktop: boolean) => void
}

export const useNotificationsStore = create<NotificationsState>()(
  persist(
    (set, get) => ({
      readIds: [],
      inTab: true,
      desktop: false,
      markRead: (id) => {
        if (get().readIds.includes(id)) return
        set({ readIds: [...get().readIds, id] })
      },
      markAllRead: (ids) => set({ readIds: [...new Set([...get().readIds, ...ids])] }),
      pruneRead: (presentIds) => {
        const present = new Set(presentIds)
        const kept = get().readIds.filter((id) => present.has(id))
        if (kept.length !== get().readIds.length) set({ readIds: kept })
      },
      setInTab: (inTab) => set({ inTab }),
      setDesktop: (desktop) => set({ desktop }),
    }),
    {
      name: 'orka-notifications',
      version: 1,
      partialize: (state) => ({ readIds: state.readIds, inTab: state.inTab, desktop: state.desktop }),
    },
  ),
)
