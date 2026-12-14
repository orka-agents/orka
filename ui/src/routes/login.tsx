import { createFileRoute, useLocation, useNavigate } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { useAuthStore } from '@/stores/auth'
import { hasPendingHashToken, takeHashToken, takeLoginReturn } from '@/lib/login-return'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { OrcaMark } from '@/components/ui/orca-mark'
import orcaHero from '@/assets/orca-hero.webp'
import { DEMO_TOKEN } from '@/demo/token'

export const Route = createFileRoute('/login')({
  component: LoginPage,
})

function LoginPage() {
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
    if (token && !isValidating && !error && location.pathname === '/login') {
      navigate({ href: takeLoginReturn(location.hash) })
    }
  }, [token, isValidating, error, location.pathname, location.hash, navigate])

  const handleSubmit = async (e: React.FormEvent) => {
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
    <div className="grid min-h-screen bg-background min-[900px]:grid-cols-2">
      <div
        aria-hidden="true"
        data-slot="login-artwork"
        className="h-40 bg-code bg-cover bg-center min-[900px]:h-auto"
        style={{ backgroundImage: `linear-gradient(to top, var(--color-code), transparent 70%), url(${orcaHero})` }}
      />
      <div className="flex items-center justify-center px-4 py-10 min-[700px]:px-12">
        <div className="w-full max-w-md space-y-6">
          <div className="space-y-3">
            <OrcaMark className="h-12 w-12" />
            <h1 className="text-[28px] leading-tight font-extrabold tracking-[-0.03em]">Orka</h1>
            <p className="text-sm text-muted-foreground">
              {import.meta.env.MODE === 'demo'
                ? "A demo of Orka's optional web dashboard on mock data in your browser. It needs no token, and everything you see or do in it can be done with the orka CLI or kubectl."
                : <>Enter your Kubernetes service account token or use <code className="font-mono text-xs">orka dashboard</code> from the CLI.</>}
            </p>
          </div>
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
              <div className="space-y-3 border-t-2 border-foreground pt-4">
                <p className="label-mono text-muted-foreground">How to get a token:</p>
                <div className="rounded-md bg-code p-3">
                  <code className="font-mono text-xs break-all text-code-foreground select-all">
                    kubectl create token default -n default
                  </code>
                </div>
                <p className="text-xs text-muted-foreground">
                  Or use the CLI: <code className="font-mono text-xs">orka dashboard --server http://localhost:8080</code>
                </p>
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  )
}
