export const GROUP_LIMIT = 6

export function matchRank(query: string, primary: string, secondary: readonly (string | undefined)[] = []): number | null {
  const needle = query.trim().toLowerCase()
  if (!needle) return null
  const name = primary.toLowerCase()
  if (name.startsWith(needle)) return 0
  if (name.includes(needle)) return 1
  const others = secondary.filter((value): value is string => Boolean(value)).map((value) => value.toLowerCase())
  if (others.some((value) => value.startsWith(needle))) return 2
  if (others.some((value) => value.includes(needle))) return 3
  return null
}

export interface RankedMatches<T> {
  items: T[]
  total: number
}

export function rankMatches<T>(
  items: readonly T[],
  query: string,
  fields: (item: T) => { primary: string; secondary?: readonly (string | undefined)[] },
  limit = GROUP_LIMIT,
): RankedMatches<T> {
  const ranked: { item: T; rank: number; index: number }[] = []
  items.forEach((item, index) => {
    const { primary, secondary } = fields(item)
    const rank = matchRank(query, primary, secondary)
    if (rank !== null) ranked.push({ item, rank, index })
  })
  ranked.sort((a, b) => a.rank - b.rank || a.index - b.index)
  return { items: ranked.slice(0, limit).map((entry) => entry.item), total: ranked.length }
}
