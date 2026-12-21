import { describe, it, expect, vi } from 'vitest'
import { render, screen, within } from '@/test/test-utils'

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return {
    ...actual,
    Link: ({ children, to, ...props }: any) => <a href={to} title={props.title} className={props.className}>{children}</a>,
  }
})

import { RightNow } from './right-now'
import type { Task } from '@/schemas/task'

const now = Date.parse('2026-12-10T12:00:00Z')
const ago = (m: number) => new Date(now - m * 60000).toISOString()

function task(name: string, phase: string, minutes: number, extra: Partial<Task['status']> = {}, agent = 'bug-fixer'): Task {
  return {
    metadata: { name, uid: name, namespace: 'default', creationTimestamp: ago(minutes) },
    spec: { type: 'agent', agentRef: { name: agent } },
    status: { phase, startTime: ago(minutes), ...extra },
  } as unknown as Task
}

describe('RightNow', () => {
  it('renders nothing when all tasks are terminal or absent', () => {
    const { container } = render(<RightNow tasks={[task('a', 'Succeeded', 5), task('b', 'Failed', 5)]} now={now} />)
    expect(container).toBeEmptyDOMElement()
    const empty = render(<RightNow tasks={[]} now={now} />)
    expect(empty.container).toBeEmptyDOMElement()
  })

  it('shows counts, rows, bar position and accessible text', () => {
    render(<RightNow tasks={[task('old', 'Running', 18), task('new', 'Running', 3), task('p', 'Pending', 1), task('s', 'Scheduled', 0)]} now={now} />)
    expect(screen.getByText('2 running')).toBeInTheDocument()
    expect(screen.getByText('1 pending, 1 scheduled')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open the board' })).toBeInTheDocument()
    const items = screen.getAllByRole('listitem')
    expect(items.map((li) => within(li).getByRole('link').textContent)).toEqual(['old', 'new'])
    expect(within(items[0]).getByText('bug-fixer · 18m')).toBeInTheDocument()
    const track = within(items[0]).getByRole('img', { name: 'running for 18 minutes' })
    expect(track.querySelector('[data-slot="right-now-bar"]')).toHaveStyle({ left: '40%' })
  })

  it('uses amber and says so when waiting on a person', () => {
    const waiting = task('w', 'Running', 3, { conditions: [{ type: 'WaitingForApproval', status: 'True' }] as never })
    render(<RightNow tasks={[waiting]} now={now} />)
    expect(screen.getByText('bug-fixer · 3m · waiting on you')).toBeInTheDocument()
    expect(document.querySelector('[data-slot="right-now-bar"]')).toHaveAttribute('data-waiting', 'true')
  })

  it('clamps old tasks and limits to six rows with a more link', () => {
    const tasks = Array.from({ length: 8 }, (_, i) => task(`t${i}`, 'Running', 60 - i))
    render(<RightNow tasks={tasks} now={now} />)
    expect(screen.getAllByRole('listitem')).toHaveLength(6)
    expect(screen.getByRole('link', { name: '2 more running' })).toHaveAttribute('href', '/tasks')
    expect(document.querySelector('[data-slot="right-now-bar"]')).toHaveStyle({ left: '0%' })
  })
})
