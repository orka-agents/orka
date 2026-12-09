import { useEffect } from 'react'
import { api } from '@/lib/api-client'
import { useAuthStore } from '@/stores/auth'
import { useUIStore } from '@/stores/ui'

interface WhoAmI {
  namespace?: string
}

export function useCallerNamespace() {
  const token = useAuthStore((s) => s.token)

  useEffect(() => {
    if (!token) return
    let current = true
    const picksBeforeRequest = useUIStore.getState().namespacePicks
    api.get<WhoAmI>('/auth/whoami')
      .then((identity) => {
        if (!current || useAuthStore.getState().token !== token) return
        const { namespacePicks, namespaceHeld, adoptCallerNamespace } = useUIStore.getState()
        adoptCallerNamespace(identity?.namespace, { keepNamespace: namespaceHeld || namespacePicks !== picksBeforeRequest })
      })
      .catch(() => {})
    return () => {
      current = false
    }
  }, [token])
}
