import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { Stat, StatStrip } from './stat-strip'

describe('StatStrip', () => {
  it('renders tiles with label, note and tone', () => {
    render(
      <StatStrip>
        <Stat value={3} label="Running" note="now" tone="running" />
      </StatStrip>,
    )
    expect(screen.getByText('3')).toHaveClass('text-status-running')
    expect(screen.getByText('Running')).toBeInTheDocument()
    expect(screen.getByText('now')).toBeInTheDocument()
  })
})
