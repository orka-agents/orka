import { describe, it, expect } from 'vitest'
import { render, screen } from '@/test/test-utils'
import { StatsCards } from './stats-cards'
import type { Task } from '@/schemas/task'

function makeTask(name: string, phase: string): Task {
  return {
    metadata: { name, namespace: 'default', uid: `uid-${name}` },
    spec: { type: 'container' },
    status: { phase: phase as any },
  }
}

function figure(label: string) {
  return screen.getByText(label).closest('[data-slot="hero-figure"]') as HTMLElement
}

describe('StatsCards', () => {
  it('loading state shows skeletons', () => {
    const { container } = render(<StatsCards isLoading />)
    expect(container.querySelectorAll('[data-slot="skeleton"]').length).toBeGreaterThan(0)
  })

  it('fills in each figure as its own source arrives', () => {
    const { container } = render(
      <StatsCards tasks={[makeTask('t1', 'Running')]} needYou={{ total: 3 }} loading={{ tasks: false, attention: true }} />,
    )
    expect(figure('Need you').querySelector('[data-slot="skeleton"]')).not.toBeNull()
    expect(figure('Running').querySelector('[data-slot="skeleton"]')).toBeNull()
    expect(figure('Running')).toHaveTextContent('1')
    expect(container.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(1)
  })

  it('shows the attention total, running count and success rate', () => {
    const tasks = [
      makeTask('t1', 'Running'),
      makeTask('t2', 'Running'),
      makeTask('t3', 'Succeeded'),
      makeTask('t4', 'Failed'),
    ]
    render(<StatsCards tasks={tasks} needYou={{ total: 7, incomplete: true }} />)
    expect(figure('Need you')).toHaveTextContent('7+')
    expect(figure('Running')).toHaveTextContent('2')
    expect(figure('Succeeded')).toHaveTextContent('50%')
    expect(screen.queryByText('Failed')).not.toBeInTheDocument()
    expect(screen.queryByText('Sessions')).not.toBeInTheDocument()
  })

  it('shows a dash for the attention total when it is unavailable', () => {
    render(<StatsCards tasks={[]} />)
    expect(figure('Need you')).toHaveTextContent('–')
    expect(figure('Running')).toHaveTextContent('0')
  })

  it('shows a not-authorized message in place of the task figures', () => {
    render(<StatsCards tasks={[]} needYou={{ total: 0 }} tasksProblem={{ forbidden: true, message: 'not authorized' }} />)
    expect(screen.getByText('Not authorized')).toBeInTheDocument()
    expect(screen.getByText(/read permission \(not authorized\)/)).toBeInTheDocument()
    expect(screen.queryByText('Running')).not.toBeInTheDocument()
    expect(figure('Need you')).toHaveTextContent('0')
  })

  it('shows a success-rate indicator derived from finished tasks', () => {
    const tasks = [
      makeTask('t1', 'Succeeded'),
      makeTask('t2', 'Succeeded'),
      makeTask('t3', 'Succeeded'),
      makeTask('t4', 'Failed'),
    ]
    render(<StatsCards tasks={tasks} />)
    expect(screen.getByText('75% success rate')).toBeInTheDocument()
    expect(figure('Succeeded')).toHaveTextContent('75%')
  })

  it('omits the success rate when nothing has finished', () => {
    render(<StatsCards tasks={[makeTask('t1', 'Running'), makeTask('t2', 'Pending')]} />)
    expect(screen.queryByText(/success rate/)).not.toBeInTheDocument()
    expect(figure('Succeeded')).toHaveTextContent('–')
  })

  it('labels rates as partial when more task pages exist', () => {
    render(<StatsCards tasks={[makeTask('t1', 'Succeeded')]} tasksTruncated />)
    expect(screen.getByText('100% of loaded finished tasks')).toBeInTheDocument()
  })
})
