import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { SectionHeader } from './section-header'

describe('SectionHeader', () => {
  it('renders the heading, count and caption', () => {
    render(<SectionHeader title="Agents" count={4} caption="updated now" />)
    expect(screen.getByRole('heading', { level: 2, name: 'Agents' })).toBeInTheDocument()
    expect(screen.getByText('4')).toBeInTheDocument()
    expect(screen.getByText('updated now')).toBeInTheDocument()
  })

  it('keeps a zero count', () => {
    render(<SectionHeader title="Agents" count={0} />)
    expect(screen.getByText('0')).toBeInTheDocument()
  })
})
