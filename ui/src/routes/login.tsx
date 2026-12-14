import { createFileRoute, useLocation, useNavigate } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { useAuthStore } from '@/stores/auth'
import { clearLoginReturn, hasPendingHashToken, loginReturn, takeHashToken } from '@/lib/login-return'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { Input } from '@/components/ui/input'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { OrcaMark } from '@/components/ui/orca-mark'
import { DEMO_TOKEN } from '@/demo/token'

export const Route = createFileRoute('/login')({
  component: LoginPage,
})

function LoginPage() {
  const [redirectFailed, setRedirectFailed] = useState(false)
  const [tokenInput, setTokenInput] = useState('')
  const [error, setError] = useState('')
  const [isValidating, setIsValidating] = useState(hasPendingHashToken)
  const { setToken, token } = useAuthStore()
  const navigate = useNavigate()
  const location = useLocation()

  useEffect(() => {
    const t = takeHashToken()
    if (!t) return
    setIsValidating(true)
    fetch('/api/v1/auth/validate', {
      headers: { 'Authorization': `Bearer ${t}` },
    }).then(res => {
      if (res.ok) {
        setToken(t)
      } else {
        setError('Token from CLI is invalid or expired. Please generate a new one.')
      }
    }).catch(() => {
      setError('Could not validate token. Is the server running?')
    }).finally(() => {
      setIsValidating(false)
    })
  }, [setToken])

  useEffect(() => {
    if (token && !isValidating && !error && !redirectFailed && location.pathname === '/login') {
      navigate({ href: loginReturn(location.hash) }).then(clearLoginReturn, () => setRedirectFailed(true))
    }
  }, [token, isValidating, error, redirectFailed, location.pathname, location.hash, navigate])

  if (redirectFailed && token) {
    return (
      <EmptyState
        headline="Signed in, but could not open the requested page"
        action={<Button onClick={() => setRedirectFailed(false)}>Try again</Button>}
      />
    )
  }

  const handleSubmit = async (e: React.SubmitEvent) => {
    e.preventDefault()
    const trimmed = tokenInput.trim()
    if (!trimmed) return

    setError('')
    setIsValidating(true)
    try {
      const res = await fetch('/api/v1/auth/validate', {
        headers: { 'Authorization': `Bearer ${trimmed}` },
      })
      if (res.ok) {
        setToken(trimmed)
      } else {
        setError('Invalid token. Please check your token and try again.')
      }
    } catch {
      setError('Invalid token. Please check your token and try again.')
    } finally {
      setIsValidating(false)
    }
  }

  return (
    <div className="flex min-h-screen items-center justify-center bg-background">
      <Card className="w-full max-w-md">
        <CardHeader className="text-center">
          <OrcaMark className="mx-auto mb-2 h-12 w-12" />
          <CardTitle className="text-2xl">Orka</CardTitle>
          <CardDescription>
            {import.meta.env.MODE === 'demo'
              ? "A demo of Orka's optional web dashboard on mock data in your browser. It needs no token, and everything you see or do in it can be done with the orka CLI or kubectl."
              : <>Enter your Kubernetes service account token or use <code className="text-xs">orka dashboard</code> from the CLI.</>}
          </CardDescription>
        </CardHeader>
        <CardContent>
          {import.meta.env.MODE === 'demo' ? (
            <div className="space-y-4">
              {error && (
                <p className="text-sm text-destructive">{error}</p>
              )}
              <Button className="w-full" disabled={isValidating} onClick={() => { setError(''); setToken(DEMO_TOKEN) }}>
                Sign in to the demo
              </Button>
            </div>
          ) : (
            <>
              <form onSubmit={handleSubmit} className="space-y-4">
                <Input
                  type="password"
                  placeholder="Paste your token here..."
                  value={tokenInput}
                  onChange={(e) => { setTokenInput(e.target.value); setError('') }}
                  autoFocus
                />
                {error && (
                  <p className="text-sm text-destructive">{error}</p>
                )}
                <Button type="submit" className="w-full" disabled={!tokenInput.trim() || isValidating}>
                  {isValidating ? 'Validating…' : 'Sign In'}
                </Button>
              </form>
              <div className="mt-6 space-y-3 border-t pt-4">
                <p className="text-sm text-muted-foreground font-medium">How to get a token:</p>
                <div className="rounded-md bg-muted p-3">
                  <code className="text-xs break-all select-all">
                    kubectl create token default -n default
                  </code>
                </div>
                <p className="text-xs text-muted-foreground">
                  Or use the CLI: <code className="text-xs">orka dashboard --server http://localhost:8080</code>
                </p>
              </div>
            </>
          )}
        </CardContent>
      </Card>
    </div>
  )
}
