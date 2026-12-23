import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { DefinitionList } from './definition-list'

describe('DefinitionList', () => {
  it('pairs terms with values and applies mono to values', () => {
    render(<DefinitionList items={[{ term: 'Image', value: 'ghcr.io/x', mono: true }, { term: 'Owner', value: 'me' }]} />)
    expect(screen.getByText('Image').tagName).toBe('DT')
    expect(screen.getByText('ghcr.io/x')).toHaveClass('font-mono')
    expect(screen.getByText('me')).not.toHaveClass('font-mono')
  })
})
