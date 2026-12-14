import { describe, it, expect, beforeEach } from 'vitest'
import { useNotificationsStore } from './notifications'

describe('notifications store', () => {
  beforeEach(() => {
    localStorage.clear()
    useNotificationsStore.setState({ readIds: [], inTab: true, desktop: false })
  })

  it('defaults to in-tab alerts on and desktop off', () => {
    const state = useNotificationsStore.getState()
    expect(state.inTab).toBe(true)
    expect(state.desktop).toBe(false)
    expect(state.readIds).toEqual([])
  })

  it('marks single and all items read without duplicates', () => {
    const { markRead, markAllRead } = useNotificationsStore.getState()
    markRead('a')
    markRead('a')
    markAllRead(['a', 'b'])
    expect(useNotificationsStore.getState().readIds).toEqual(['a', 'b'])
  })

  it('prunes read ids that are no longer present', () => {
    useNotificationsStore.getState().markAllRead(['a', 'b', 'c'])
    useNotificationsStore.getState().pruneRead(['b', 'x'])
    expect(useNotificationsStore.getState().readIds).toEqual(['b'])
  })

  it('persists to localStorage', () => {
    useNotificationsStore.getState().markRead('a')
    useNotificationsStore.getState().setDesktop(true)
    const saved = JSON.parse(localStorage.getItem('orka-notifications') ?? '{}')
    expect(saved.state).toEqual({ readIds: ['a'], inTab: true, desktop: true })
  })
})
