import { describe, it, expect, vi, beforeAll, beforeEach } from 'vitest'
import { render, screen } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'
import type { CommandGroup } from '@/hooks/use-command-items'

const groups: { value: CommandGroup[] } = { value: [] }
vi.mock('@/hooks/use-command-items', () => ({ useCommandItems: () => groups.value }))

import { CommandPalette } from './command-palette'

const select = vi.fn()
const item = (id: string, label: string, hint?: string) => ({ id, label, hint, onSelect: () => select(id) })

describe('CommandPalette', () => {
  beforeAll(() => {
    if (!HTMLElement.prototype.scrollIntoView) HTMLElement.prototype.scrollIntoView = () => {}
  })
  beforeEach(() => {
    select.mockClear()
    groups.value = [
      { label: 'Tasks', items: [item('t1', 'alpha-task', 'agent'), item('t2', 'beta-task')], truncatedNote: 'Showing matches from the loaded tasks only.' },
      { label: 'Commands', items: [item('c1', 'New task')] },
    ]
  })

  it('focuses the input, moves with arrows, activates with Enter and announces the count', async () => {
    const user = userEvent.setup()
    render(<CommandPalette open onOpenChange={() => {}} />)
    const input = await screen.findByRole('combobox')
    expect(input).toHaveFocus()
    expect(screen.getAllByRole('option')).toHaveLength(3)
    expect(screen.getByRole('status')).toHaveTextContent('3 results')
    expect(screen.getByText('Showing matches from the loaded tasks only.')).toBeInTheDocument()
    expect(screen.getAllByRole('option')[0]).toHaveAttribute('aria-selected', 'true')

    await user.keyboard('{ArrowDown}{ArrowDown}')
    expect(screen.getAllByRole('option')[2]).toHaveAttribute('aria-selected', 'true')
    expect(input).toHaveAttribute('aria-activedescendant', screen.getAllByRole('option')[2].id)
    await user.keyboard('{Enter}')
    expect(select).toHaveBeenCalledWith('c1')
  })

  it('selects on hover and activates on click', async () => {
    const user = userEvent.setup()
    render(<CommandPalette open onOpenChange={() => {}} />)
    const options = await screen.findAllByRole('option')
    await user.hover(options[1])
    expect(options[1]).toHaveAttribute('aria-selected', 'true')
    await user.click(options[1])
    expect(select).toHaveBeenCalledWith('t2')
  })

  it('does not claim there are no matches while a search is running or after it failed', async () => {
    groups.value = [{ label: 'Tasks', items: [], pending: true }, { label: 'Commands', items: [] }]
    const { rerender } = render(<CommandPalette open onOpenChange={() => {}} />)
    expect(await screen.findByRole('status')).toHaveTextContent('Searching…')
    expect(screen.queryByText(/No matches/)).not.toBeInTheDocument()

    groups.value = [{ label: 'Tasks', items: [], problem: 'Could not search tasks.' }, { label: 'Commands', items: [item('c1', 'New task')] }]
    rerender(<CommandPalette open onOpenChange={() => {}} />)
    expect(screen.getByText('Could not search tasks.')).toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent('1 result. Could not search tasks.')

    groups.value = [{ label: 'Tasks', items: [], problem: 'Could not search tasks.' }, { label: 'Commands', items: [] }]
    rerender(<CommandPalette open onOpenChange={() => {}} />)
    expect(screen.getByRole('status')).toHaveTextContent(/is incomplete\. Could not search tasks\./)
    expect(screen.queryByText(/No matches/)).not.toBeInTheDocument()
  })

  it('shows the no-match message and announces it', async () => {
    const user = userEvent.setup()
    groups.value = [{ label: 'Commands', items: [] }]
    render(<CommandPalette open onOpenChange={() => {}} />)
    await user.type(await screen.findByRole('combobox'), 'zzz')
    expect(screen.getAllByText('No matches for “zzz”').length).toBeGreaterThan(0)
    expect(screen.queryAllByRole('option')).toHaveLength(0)
  })
})
