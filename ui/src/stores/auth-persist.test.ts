import { afterEach, describe, expect, it, vi } from 'vitest'

function memoryStorage(entries: Record<string, string> = {}) {
  const items = new Map(Object.entries(entries))
  return {
    items,
    getItem: (key: string) => items.get(key) ?? null,
    setItem: (key: string, value: string) => void items.set(key, value),
    removeItem: (key: string) => void items.delete(key),
  }
}

async function loadStore(local: ReturnType<typeof memoryStorage>, session: ReturnType<typeof memoryStorage>) {
  vi.resetModules()
  vi.stubGlobal('localStorage', local)
  vi.stubGlobal('sessionStorage', session)
  const { useAuthStore } = await import('./auth')
  return useAuthStore
}

describe('persisted bearer token', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('keeps the token in session storage only', async () => {
    const local = memoryStorage()
    const session = memoryStorage()
    const store = await loadStore(local, session)

    store.getState().setToken('tab-scoped-token')

    expect(session.items.get('orka-auth')).toContain('tab-scoped-token')
    expect(local.items.has('orka-auth')).toBe(false)
  })

  it('drops a token that an earlier version left in local storage', async () => {
    const legacy = JSON.stringify({ state: { token: 'long-lived-token' }, version: 0 })
    const local = memoryStorage({ 'orka-auth': legacy })
    const session = memoryStorage()
    const store = await loadStore(local, session)

    expect(local.items.has('orka-auth')).toBe(false)
    expect(store.getState().token).toBeNull()
  })

  it('restores a token saved earlier in the same tab', async () => {
    const saved = JSON.stringify({ state: { token: 'same-tab-token' }, version: 0 })
    const store = await loadStore(memoryStorage(), memoryStorage({ 'orka-auth': saved }))

    expect(store.getState().token).toBe('same-tab-token')
  })
})
