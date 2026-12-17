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

  it('shows the no-match message and announces it', async () => {
    const user = userEvent.setup()
    groups.value = [{ label: 'Commands', items: [] }]
    render(<CommandPalette open onOpenChange={() => {}} />)
    await user.type(await screen.findByRole('combobox'), 'zzz')
    expect(screen.getAllByText('No matches for “zzz”').length).toBeGreaterThan(0)
    expect(screen.queryAllByRole('option')).toHaveLength(0)
  })

  it('closes on Escape', async () => {
    const user = userEvent.setup()
    const onOpenChange = vi.fn()
    render(<CommandPalette open onOpenChange={onOpenChange} />)
    await screen.findByRole('combobox')
    await user.keyboard('{Escape}')
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
})
