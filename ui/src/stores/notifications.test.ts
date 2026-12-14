import { describe, it, expect, beforeEach } from 'vitest'
import { useNotificationsStore } from './notifications'

describe('notifications store', () => {
  beforeEach(() => {
    localStorage.clear()
    useNotificationsStore.setState({ readIds: {}, inTab: true, desktop: false })
  })

  it('defaults to in-tab alerts on and desktop off', () => {
    const state = useNotificationsStore.getState()
    expect(state.inTab).toBe(true)
    expect(state.desktop).toBe(false)
    expect(state.readIds).toEqual({})
  })

  it('marks single and all items read without duplicates', () => {
    const { markRead, markAllRead } = useNotificationsStore.getState()
    markRead('default', 'a')
    markRead('default', 'a')
    markAllRead('default', ['a', 'b'])
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['a', 'b'] })
  })

  it('prunes read ids that are no longer present', () => {
    useNotificationsStore.getState().markAllRead('default', ['a', 'b', 'c'])
    useNotificationsStore.getState().pruneRead('default', ['b', 'x'])
    expect(useNotificationsStore.getState().readIds).toEqual({ default: ['b'] })
  })

  it('keeps marks per namespace and drops a namespace once nothing is left', () => {
    const store = useNotificationsStore.getState()
    store.markAllRead('team-a', ['a'])
    store.markAllRead('team-b', ['b'])
    store.pruneRead('team-a', ['b'])
    expect(useNotificationsStore.getState().readIds).toEqual({ 'team-b': ['b'] })
    store.pruneRead('team-c', [])
    expect(useNotificationsStore.getState().readIds).toEqual({ 'team-b': ['b'] })
  })

  it('persists to localStorage', () => {
    useNotificationsStore.getState().markRead('default', 'a')
    useNotificationsStore.getState().setDesktop(true)
    const saved = JSON.parse(localStorage.getItem('orka-notifications') ?? '{}')
    expect(saved.state).toEqual({ readIds: { default: ['a'] }, inTab: true, desktop: true })
  })

  it('discards version 1 marks that were not tied to a namespace', async () => {
    localStorage.setItem('orka-notifications', JSON.stringify({ state: { readIds: ['a', 'b'], inTab: false, desktop: true }, version: 1 }))
    await useNotificationsStore.persist.rehydrate()
    expect(useNotificationsStore.getState().readIds).toEqual({})
    expect(useNotificationsStore.getState().inTab).toBe(false)
    expect(useNotificationsStore.getState().desktop).toBe(true)
  })
})
