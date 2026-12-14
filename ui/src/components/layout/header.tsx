import { Link, useNavigate } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { ChevronDown, LogOut, Menu, Monitor, Moon, PanelLeftClose, PanelLeftOpen, Search, Sun } from 'lucide-react'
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
import { useResolvedTheme } from '@/hooks/use-resolved-theme'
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

function ThemeSwitch() {
  const theme = useUIStore((s) => s.theme)
  const setTheme = useUIStore((s) => s.setTheme)
  const current = THEMES.find((option) => option.value === theme) ?? THEMES[0]
  const next = useResolvedTheme() === 'dark' ? 'light' : 'dark'
  const label = `Switch to ${next} mode`
  return (
    <div className="flex items-center">
      <Button variant="ghost" size="icon" className="relative rounded-r-none" aria-label={label} title={label} onClick={() => setTheme(next)}>
        <Sun aria-hidden="true" className="size-4 rotate-0 scale-100 motion-safe:transition-transform motion-safe:duration-200 dark:-rotate-90 dark:scale-0" />
        <Moon aria-hidden="true" className="absolute size-4 rotate-90 scale-0 motion-safe:transition-transform motion-safe:duration-200 dark:rotate-0 dark:scale-100" />
      </Button>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button variant="ghost" size="icon" className="w-7 rounded-l-none" aria-label={`Theme options, current preference ${current.label}`} title="Theme options">
            <ChevronDown className="size-3.5" aria-hidden="true" />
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
    </div>
  )
}

export function Header() {
  const [searchOpen, setSearchOpen] = useState(false)
  const shortcutHint = isApplePlatform() ? '⌘K' : 'Ctrl K'

  const { clearToken } = useAuthStore()
  const sidebarCollapsed = useUIStore((s) => s.sidebarCollapsed)
  const toggleSidebar = useUIStore((s) => s.toggleSidebar)
  const sidebarLabel = sidebarCollapsed ? 'Expand sidebar' : 'Collapse sidebar'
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
    <header className="z-20 flex h-14 shrink-0 items-center justify-between border-b border-border/80 bg-background px-2 sm:px-4 md:h-16 md:px-6">
      <div className="flex items-center gap-1 sm:gap-3 lg:w-[216px]">
        <Button
          variant="ghost"
          size="icon"
          className="md:hidden"
          aria-label="Open menu"
          onClick={() => setMobileSidebarOpen(true)}
        >
          <Menu className="h-4 w-4" />
        </Button>
        <Button
          variant="ghost"
          size="icon"
          className="hidden text-muted-foreground md:-ml-2.5 md:inline-flex"
          aria-label={sidebarLabel}
          title={sidebarLabel}
          aria-expanded={!sidebarCollapsed}
          aria-controls="main-sidebar"
          onClick={toggleSidebar}
        >
          {sidebarCollapsed ? <PanelLeftOpen aria-hidden="true" /> : <PanelLeftClose aria-hidden="true" />}
        </Button>
        <Link to="/" className="flex items-center gap-2 text-[21px] max-[360px]:gap-1 max-[360px]:text-lg font-extrabold tracking-[-0.05em] text-foreground">
          <OrcaMark small className="size-7" />
          <span>Orka</span>
        </Link>
      </div>
      <div className="flex min-w-0 flex-1 justify-end min-[360px]:px-2 md:justify-center md:px-6">
        <button
          type="button"
          aria-label={SEARCH_LABEL}
          aria-keyshortcuts="Control+K Meta+K"
          onClick={() => setSearchOpen(true)}
          className="flex h-9 w-9 items-center justify-center gap-2 rounded-md border-border text-sm text-muted-foreground transition-colors hover:bg-well hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring md:w-full md:max-w-[420px] md:justify-start md:border md:border-border/70 md:bg-bar md:pr-2 md:pl-3"
        >
          <Search className="h-4 w-4 shrink-0" aria-hidden="true" />
          <span className="hidden truncate text-[13px] md:inline">{SEARCH_LABEL}</span>
          <kbd className="ml-auto hidden rounded border border-border/80 bg-background px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground md:inline">{shortcutHint}</kbd>
        </button>
      </div>
      <CommandPalette open={searchOpen} onOpenChange={setSearchOpen} />
      <div className="flex items-center gap-0.5 sm:gap-1">
        {import.meta.env.MODE === 'demo' && (
          <span
            title="Orka's optional web dashboard, on mock data in your browser. Nothing is sent to a cluster or a model, and everything you see or do in it can be done with the orka CLI or kubectl."
            className="label-mono mr-3 hidden shrink-0 items-center gap-1.5 border-r border-border pr-4 font-medium text-muted-foreground sm:inline-flex"
          >
            Demo
          </span>
        )}
        <NotificationsBell />
        <ThemeSwitch />
        <Button
          variant="ghost"
          size="icon"
          onClick={handleLogout}
          className="sm:ml-1"
          aria-label="Log out"
        >
          <LogOut className="h-4 w-4" />
        </Button>
      </div>
    </header>
  )
}
