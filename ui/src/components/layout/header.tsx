import { Link, useNavigate } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { LogOut, Menu, Monitor, Moon, Search, Sun } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { NotificationsBell } from '@/components/layout/notifications'
import { CommandPalette } from '@/components/layout/command-palette'
import { OrcaMark } from '@/components/ui/orca-mark'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { useUIStore, type ThemePreference } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'

const THEMES = [
  { value: 'system', label: 'System', Icon: Monitor },
  { value: 'light', label: 'Light', Icon: Sun },
  { value: 'dark', label: 'Dark', Icon: Moon },
] as const

const SEARCH_LABEL = 'Search tasks, agents and commands'

function isApplePlatform() {
  if (typeof navigator === 'undefined') return false
  return /Mac|iPhone|iPad|iPod/.test(navigator.platform || navigator.userAgent)
}

export function Header() {
  const [searchOpen, setSearchOpen] = useState(false)
  const shortcutHint = isApplePlatform() ? '⌘K' : 'Ctrl K'

  const theme = useUIStore((s) => s.theme)
  const setTheme = useUIStore((s) => s.setTheme)
  const current = THEMES.find((option) => option.value === theme) ?? THEMES[0]
  const { clearToken } = useAuthStore()
  const setMobileSidebarOpen = useUIStore((s) => s.setMobileSidebarOpen)
  const navigate = useNavigate()

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key.toLowerCase() !== 'k' || !(event.metaKey || event.ctrlKey) || event.altKey || event.shiftKey) return
      event.preventDefault()
      setSearchOpen((open) => !open)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  const handleLogout = () => {
    clearToken()
    navigate({ to: '/login' })
  }

  return (
    <header className="z-20 flex h-14 shrink-0 items-center justify-between border-b border-border bg-bar px-4 md:px-6">
      <div className="flex items-center gap-3">
        <Button
          variant="ghost"
          size="icon"
          className="md:hidden"
          aria-label="Open menu"
          onClick={() => setMobileSidebarOpen(true)}
        >
          <Menu className="h-4 w-4" />
        </Button>
        <Link to="/" className="flex items-center gap-2 text-base font-extrabold tracking-tight text-foreground">
          <OrcaMark small className="h-6 w-6" />
          <span>Orka</span>
        </Link>
      </div>
      <div className="flex min-w-0 flex-1 justify-end px-2 md:justify-center md:px-6">
        <button
          type="button"
          aria-label={SEARCH_LABEL}
          aria-keyshortcuts="Control+K Meta+K"
          onClick={() => setSearchOpen(true)}
          className="flex h-9 w-9 items-center justify-center gap-2 rounded-md border-border text-sm text-muted-foreground transition-colors hover:bg-well hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring md:h-8 md:w-full md:max-w-md md:justify-start md:border md:bg-background md:pr-1.5 md:pl-2.5"
        >
          <Search className="h-4 w-4 shrink-0" aria-hidden="true" />
          <span className="hidden truncate md:inline">{SEARCH_LABEL}</span>
          <kbd className="ml-auto hidden rounded-sm border border-border px-1.5 font-mono text-xs font-medium md:inline">{shortcutHint}</kbd>
        </button>
      </div>
      <CommandPalette open={searchOpen} onOpenChange={setSearchOpen} />
      <div className="flex items-center gap-2">
        {import.meta.env.MODE === 'demo' && (
          <span
            title="Orka's optional web dashboard, on mock data in your browser. Nothing is sent to a cluster or a model, and everything you see or do in it can be done with the orka CLI or kubectl."
            className="mr-2 hidden shrink-0 rounded-full border border-border px-2.5 py-0.5 text-xs font-medium text-muted-foreground sm:inline"
          >
            Demo<span className="hidden lg:inline"> · optional dashboard, mock data</span>
          </span>
        )}
        <NotificationsBell />
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon" aria-label={`Theme: ${current.label}`}>
              <current.Icon className="h-4 w-4" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            <DropdownMenuRadioGroup value={theme} onValueChange={(value) => setTheme(value as ThemePreference)}>
              {THEMES.map(({ value, label, Icon }) => (
                <DropdownMenuRadioItem key={value} value={value}>
                  <Icon className="h-4 w-4" aria-hidden="true" />
                  {label}
                </DropdownMenuRadioItem>
              ))}
            </DropdownMenuRadioGroup>
          </DropdownMenuContent>
        </DropdownMenu>
        <Button
          variant="ghost"
          size="icon"
          onClick={handleLogout}
          aria-label="Log out"
        >
          <LogOut className="h-4 w-4" />
        </Button>
      </div>
    </header>
  )
}
