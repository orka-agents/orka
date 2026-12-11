import { create } from 'zustand'
import { persist, type PersistStorage, type StorageValue } from 'zustand/middleware'

interface AuthState {
  token: string | null
  setToken: (token: string) => void
  clearToken: () => void
}

const authStorageKey = 'orka-auth'

function browserStorage(kind: 'localStorage' | 'sessionStorage'): Storage | undefined {
  try {
    return globalThis[kind]
  } catch {
    return undefined
  }
}

function removeLegacyPersistentToken() {
  try {
    browserStorage('localStorage')?.removeItem(authStorageKey)
  } catch {
    return
  }
}

const sessionTokenStorage: PersistStorage<Pick<AuthState, 'token'>> = {
  getItem: (name) => {
    try {
      const value = browserStorage('sessionStorage')?.getItem(name)
      return value ? (JSON.parse(value) as StorageValue<Pick<AuthState, 'token'>>) : null
    } catch {
      return null
    }
  },
  setItem: (name, value) => {
    try {
      browserStorage('sessionStorage')?.setItem(name, JSON.stringify(value))
    } catch {
      return
    }
  },
  removeItem: (name) => {
    try {
      browserStorage('sessionStorage')?.removeItem(name)
    } catch {
      return
    }
  },
}

removeLegacyPersistentToken()

export const useAuthStore = create<AuthState>()(
  persist(
    (set) => ({
      token: null,
      setToken: (token: string) => set({ token }),
      clearToken: () => set({ token: null }),
    }),
    {
      name: authStorageKey,
      storage: sessionTokenStorage,
      partialize: (state) => ({ token: state.token }),
    }
  )
)
