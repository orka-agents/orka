import { useCallback, useState } from 'react'
import { useUIStore } from '@/stores/ui'

export function useNamespacedState(initial: string) {
  const namespace = useUIStore((s) => s.namespace)
  const [entry, setEntry] = useState({ namespace, value: initial })
  const setValue = useCallback((value: string) => setEntry({ namespace, value }), [namespace])
  return [entry.namespace === namespace ? entry.value : initial, setValue] as const
}
