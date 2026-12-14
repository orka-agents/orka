import { useNavigate } from '@tanstack/react-router'
import { useCallback } from 'react'
import { toast } from 'sonner'

export function useAppNavigate() {
  const navigate = useNavigate()
  return useCallback<typeof navigate>(async (options) => {
    try {
      await navigate(options)
    } catch {
      toast.error('Could not open the requested page. Try again.')
    }
  }, [navigate])
}
