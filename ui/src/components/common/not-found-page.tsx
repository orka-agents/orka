import { Link, useLocation } from '@tanstack/react-router'
import { Compass, SearchX, type LucideIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'

interface NotFoundViewProps {
  title: string
  headline: string
  hint?: string
  action: React.ReactNode
  icon?: LucideIcon
}

export function NotFoundView({ title, headline, hint, action, icon = SearchX }: NotFoundViewProps) {
  return (
    <Page>
      <PageHeader title={title} />
      <EmptyState icon={icon} headline={headline} hint={hint} action={action} />
    </Page>
  )
}

interface AccessErrorViewProps {
  title: string
  error: unknown
  resource: string
  action: React.ReactNode
}

export function AccessErrorView({ title, error, resource, action }: AccessErrorViewProps) {
  return (
    <Page>
      <PageHeader title={title} />
      <ListAccessError error={error} resource={resource} action={action} />
    </Page>
  )
}

export function NotFoundPage() {
  const { pathname } = useLocation()
  return (
    <NotFoundView
      title="Page not found"
      icon={Compass}
      headline={`Nothing lives at ${pathname}`}
      hint="The address may be mistyped, or the page may have moved."
      action={
        <Button asChild>
          <Link to="/">Go to Dashboard</Link>
        </Button>
      }
    />
  )
}
