import { describe, it, expect } from 'vitest'
import { parseTaskTypeParam } from './task-type-param'

describe('parseTaskTypeParam', () => {
  it('accepts known task types', () => {
    expect(parseTaskTypeParam('ai')).toBe('ai')
    expect(parseTaskTypeParam('agent')).toBe('agent')
    expect(parseTaskTypeParam('container')).toBe('container')
  })

  it('ignores unknown values', () => {
    expect(parseTaskTypeParam('vm')).toBeUndefined()
    expect(parseTaskTypeParam(3)).toBeUndefined()
    expect(parseTaskTypeParam(undefined)).toBeUndefined()
  })
})
