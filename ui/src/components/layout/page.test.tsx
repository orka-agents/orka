import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { Page } from './page'

describe('Page', () => {
  it('renders children in the centred container', () => {
    render(<Page data-testid="p">content</Page>)
    expect(screen.getByTestId('p')).toHaveClass('max-w-[1120px]', 'mx-auto', 'gap-8')
    expect(screen.getByText('content')).toBeInTheDocument()
  })
})
