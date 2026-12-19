import { useCallback } from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { ChatPage } from '@/components/chat/chat-page'
import { useAppNavigate } from '@/hooks/use-app-navigate'

export const Route = createFileRoute('/chat')({
  validateSearch: (search: Record<string, unknown>): { session?: string } => ({
    session: typeof search.session === 'string' && search.session ? search.session : undefined,
  }),
  component: ChatRoute,
})

function ChatRoute() {
  const { session } = Route.useSearch()
  const navigate = useAppNavigate()
  const clearSession = useCallback(() => {
    void navigate({ to: '/chat', search: {}, replace: true })
  }, [navigate])
  return <ChatPage resumeSessionId={session} onResumed={clearSession} />
}
