import { describe, it, expect } from 'vitest'
import { matchRank, rankMatches } from './command-search'

describe('matchRank', () => {
  it('ranks prefix before substring before secondary fields, case-insensitively', () => {
    expect(matchRank('DEP', 'deploy-api')).toBe(0)
    expect(matchRank('api', 'deploy-api')).toBe(1)
    expect(matchRank('fix', 'deploy-api', ['fixer'])).toBe(2)
    expect(matchRank('ix', 'deploy-api', ['fixer'])).toBe(3)
    expect(matchRank('zzz', 'deploy-api', ['fixer', undefined])).toBeNull()
  })

  it('never matches an empty query', () => {
    expect(matchRank('  ', 'anything')).toBeNull()
  })
})

describe('rankMatches', () => {
  const names = ['build-api', 'api-docs', 'apiary', 'unrelated']

  it('orders prefix matches first and keeps input order within a rank', () => {
    const result = rankMatches(names, 'api', (name) => ({ primary: name }))
    expect(result.items).toEqual(['api-docs', 'apiary', 'build-api'])
    expect(result.total).toBe(3)
  })

  it('caps the list but reports the full match count', () => {
    const many = Array.from({ length: 10 }, (_, i) => `task-${i}`)
    const result = rankMatches(many, 'task', (name) => ({ primary: name }))
    expect(result.items).toHaveLength(6)
    expect(result.total).toBe(10)
  })

  it('matches on secondary fields and returns nothing when nothing matches', () => {
    const tasks = [{ name: 'a1', agent: 'reviewer' }, { name: 'b2', agent: 'writer' }]
    const by = (t: { name: string; agent: string }) => ({ primary: t.name, secondary: [t.agent] })
    expect(rankMatches(tasks, 'review', by).items).toEqual([tasks[0]])
    expect(rankMatches(tasks, 'nope', by)).toEqual({ items: [], total: 0 })
  })
})
