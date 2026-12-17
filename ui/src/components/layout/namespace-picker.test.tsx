import { describe, it, expect, beforeAll, beforeEach, vi } from 'vitest'
import { render, screen } from '@/test/test-utils'
import userEvent from '@testing-library/user-event'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

import { useUIStore } from '@/stores/ui'
import { NamespacePicker } from './namespace-picker'

describe('NamespacePicker', () => {
  beforeAll(() => {
    if (!HTMLElement.prototype.hasPointerCapture) HTMLElement.prototype.hasPointerCapture = () => false
    if (!HTMLElement.prototype.setPointerCapture) HTMLElement.prototype.setPointerCapture = () => {}
    if (!HTMLElement.prototype.releasePointerCapture) HTMLElement.prototype.releasePointerCapture = () => {}
    if (!HTMLElement.prototype.scrollIntoView) HTMLElement.prototype.scrollIntoView = () => {}
  })

  beforeEach(() => {
    useUIStore.setState({ namespace: 'default', recentNamespaces: ['default'], callerNamespace: null })
  })

  it('renders namespace selector', () => {
    render(<NamespacePicker />)
    expect(screen.getByText('default')).toBeInTheDocument()
  })

  it('names the namespace selector', () => {
    render(<NamespacePicker />)
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveTextContent('default')
  })

  it("offers the caller's and recent namespaces instead of two fixed entries", async () => {
    const user = userEvent.setup()
    useUIStore.setState({ namespace: 'team-a', recentNamespaces: ['team-a', 'team-b'], callerNamespace: 'team-a' })
    render(<NamespacePicker />)
    await user.click(screen.getByRole('combobox', { name: 'Namespace' }))
    const options = await screen.findAllByRole('option')
    expect(options.map((option) => option.textContent)).toEqual(['team-a', 'team-b', 'Other namespace…'])

    await user.click(screen.getByRole('option', { name: 'team-b' }))
    expect(useUIStore.getState().namespace).toBe('team-b')
  })

  it('switches to a typed namespace and remembers it', async () => {
    const user = userEvent.setup()
    render(<NamespacePicker />)
    await user.click(screen.getByRole('combobox', { name: 'Namespace' }))
    await user.click(await screen.findByRole('option', { name: 'Other namespace…' }))
    await user.type(screen.getByRole('textbox', { name: 'Namespace name' }), 'team-c{Enter}')

    expect(useUIStore.getState().namespace).toBe('team-c')
    expect(useUIStore.getState().recentNamespaces).toEqual(['team-c', 'default'])
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveTextContent('team-c')
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveFocus()
  })

  it('leaves focus where the user moved it when an empty field loses focus', async () => {
    const user = userEvent.setup()
    render(<NamespacePicker />)
    await user.click(screen.getByRole('combobox', { name: 'Namespace' }))
    await user.click(await screen.findByRole('option', { name: 'Other namespace…' }))
    expect(screen.getByRole('textbox', { name: 'Namespace name' })).toHaveFocus()
    await user.tab()

    expect(screen.queryByRole('textbox', { name: 'Namespace name' })).not.toBeInTheDocument()
    expect(document.body).toHaveFocus()
  })

  it('rejects a typed namespace that is not a DNS-1123 label', async () => {
    const user = userEvent.setup()
    render(<NamespacePicker />)
    await user.click(screen.getByRole('combobox', { name: 'Namespace' }))
    await user.click(await screen.findByRole('option', { name: 'Other namespace…' }))
    const input = screen.getByRole('textbox', { name: 'Namespace name' })
    await user.type(input, 'Team_A{Enter}')

    expect(input).toHaveAttribute('aria-invalid', 'true')
    expect(screen.getByRole('alert')).toHaveTextContent('DNS-1123')
    expect(screen.getByRole('alert')).not.toHaveClass('hidden')
    expect(useUIStore.getState().namespace).toBe('default')

    await user.keyboard('{Escape}')
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveTextContent('default')
    expect(screen.getByRole('combobox', { name: 'Namespace' })).toHaveFocus()
  })

  it('shows the task count in the caption only when known', () => {
    const { rerender } = render(<NamespacePicker />)
    expect(screen.getByText('Namespace')).toBeInTheDocument()
    rerender(<NamespacePicker taskCount={{ count: 22, truncated: false }} />)
    expect(screen.getByText('Namespace · 22 tasks')).toBeInTheDocument()
    rerender(<NamespacePicker taskCount={{ count: 100, truncated: true }} />)
    expect(screen.getByText('Namespace · 100+ tasks')).toBeInTheDocument()
  })
})
