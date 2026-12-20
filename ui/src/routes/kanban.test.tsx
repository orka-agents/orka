import { describe, expect, it, vi } from 'vitest'

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    createFileRoute: (_path: string) => (opts: any) => ({ ...opts, path: _path, useSearch: () => ({ review: 'selected' }) }),
  }
})

import { Route } from './kanban'
import { Route as ApprovalsRoute } from './approvals'
import { ApprovalsInbox } from '@/components/approvals/approvals-inbox'

describe('/kanban and /approvals routes', () => {
  it('accepts only the attention and phase board views', () => {
    const validateSearch = (Route as any).validateSearch as (search: Record<string, unknown>) => { view?: string }
    expect(Route.path).toBe('/kanban')
    expect(validateSearch({ view: 'attention' })).toEqual({ view: 'attention' })
    expect(validateSearch({ view: 'phase' })).toEqual({ view: 'phase' })
    expect(validateSearch({ view: 'bogus' })).toEqual({ view: 'phase' })
    expect(validateSearch({})).toEqual({ view: undefined })
  })

  it('mounts the approvals inbox for the requested review and validates its identifier', () => {
    expect(ApprovalsRoute.path).toBe('/approvals')
    const { component, validateSearch } = ApprovalsRoute as any
    expect(validateSearch({ review: 'approval:one:two' })).toEqual({ review: 'approval:one:two' })
    expect(validateSearch({ review: '' })).toEqual({})
    expect(validateSearch({ review: 123 })).toEqual({})
    const inbox = component()
    expect(inbox.type).toBe(ApprovalsInbox)
    expect(inbox.props.review).toBe('selected')
  })
})
