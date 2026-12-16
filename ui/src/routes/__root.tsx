import { createRootRoute, Outlet, useNavigate, useLocation } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import lightIcon from '@/assets/favicon-light.svg?inline'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { RootLayout } from '@/components/layout/root-layout'
import { useAuthStore } from '@/stores/auth'
import { useResolvedTheme } from '@/hooks/use-resolved-theme'
import { hasPendingHashToken, rememberLoginReturn } from '@/lib/login-return'

function RootComponent() {
  const location = useLocation()
  const token = useAuthStore((s) => s.token)
  const theme = useResolvedTheme()

  useEffect(() => {
    const dark = theme === 'dark'
    document.documentElement.classList.toggle('dark', dark)
    const icon = document.querySelector<HTMLLinkElement>('#app-icon')
    if (icon) icon.href = dark ? `${import.meta.env.BASE_URL}favicon.svg` : lightIcon
  }, [theme])

  if (location.pathname === '/login') {
    return <Outlet />
  }

  if (!token || hasPendingHashToken()) {
    return <SignInRedirect key={location.href} path={location.pathname + location.searchStr} hash={location.hash} />
  }

  return <RootLayout />
}

function SignInRedirect({ path, hash }: { path: string; hash: string }) {
  const [failed, setFailed] = useState(false)
  const navigate = useNavigate()

  useEffect(() => {
    if (failed) return
    rememberLoginReturn(path)
    navigate({ to: '/login', ...(hash && { hash }) }).catch(() => setFailed(true))
  }, [failed, path, hash, navigate])

  if (!failed) return null
  return (
    <EmptyState
      headline="Could not open sign-in"
      action={<Button onClick={() => setFailed(false)}>Try again</Button>}
    />
  )
}

export const Route = createRootRoute({
  component: RootComponent,
})
