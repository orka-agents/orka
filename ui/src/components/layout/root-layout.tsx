import { lazy, Suspense, useLayoutEffect, useRef } from 'react'
import { Outlet, useLocation } from '@tanstack/react-router'
import { Sidebar } from './sidebar'
import { Header } from './header'
import { TabBar } from './tab-bar'
import { Toaster } from '@/components/ui/sonner'
import { useIsMobile } from '@/hooks/use-media-query'
import { cn } from '@/lib/utils'
import { useUIStore } from '@/stores/ui'
import { useTourStore } from '@/demo/tour/store'
import { useCallerNamespace } from '@/hooks/use-caller-namespace'

const DemoTour = import.meta.env.MODE === 'demo'
  ? lazy(() => import('@/demo/tour/tour').then((m) => ({ default: m.TourPanel })))
  : null

const useTourOpen = import.meta.env.MODE === 'demo' ? () => useTourStore((s) => s.open) : () => false

function useTabBarVisible() {
  const isMobile = useIsMobile()
  const drawerOpen = useUIStore((s) => s.mobileSidebarOpen)
  const tourOpen = useTourOpen()
  return isMobile && !drawerOpen && !tourOpen
}

export function RootLayout() {
  useCallerNamespace()
  const isMobile = useIsMobile()
  const mobileSidebarOpen = useUIStore((s) => s.mobileSidebarOpen)
  const pageInert = isMobile && mobileSidebarOpen
  const tabBarVisible = useTabBarVisible()
  const { pathname } = useLocation()
  const section = pathname.split('/')[1] ?? ''
  const mainRef = useRef<HTMLElement>(null)
  useLayoutEffect(() => {
    if (mainRef.current) mainRef.current.scrollTop = 0
  }, [pathname])
  return (
    <div className="flex h-screen flex-col overflow-hidden">
      <div className="shrink-0" inert={pageInert}>
        <Header />
      </div>
      <div className="flex min-h-0 flex-1">
        <Sidebar />
        <div className="flex min-w-0 flex-1 flex-col overflow-hidden" inert={pageInert} data-testid="page-content">
          <main key={section} ref={mainRef} className={cn(
            'relative min-w-0 flex-1 overflow-y-auto overflow-x-hidden p-4 md:p-6',
            tabBarVisible && 'pb-[calc(5rem+env(safe-area-inset-bottom))]',
          )}>
            <div className="h-full animate-page-enter">
              <Outlet />
            </div>
          </main>
          {DemoTour && <Suspense fallback={null}><DemoTour slot="bottom" /></Suspense>}
        </div>
        {DemoTour && <Suspense fallback={null}><DemoTour slot="rail" /></Suspense>}
      </div>
      {tabBarVisible && <TabBar />}
      <Toaster />
    </div>
  )
}
