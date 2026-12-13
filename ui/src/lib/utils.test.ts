import { describe, it, expect } from 'vitest'
import { humanizeCamelCase } from './utils'

describe('humanizeCamelCase', () => {
  it('splits camelCase into lowercase words', () => {
    expect(humanizeCamelCase('threadReplies')).toBe('thread replies')
    expect(humanizeCamelCase('lastInboundActivity')).toBe('last inbound activity')
  })

  it('leaves single words alone', () => {
    expect(humanizeCamelCase('reactions')).toBe('reactions')
  })
})
