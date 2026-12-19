// Search-param validators for CI routes that the router needs without
// loading the (lazy) page code.
import type { CacheFilters } from '../../api/queries'

const sorts = ['last_used', 'created', 'size'] as const

export function validateCaches(s: Record<string, unknown>): CacheFilters {
  const out: CacheFilters = {}
  if (typeof s.key === 'string' && s.key.trim()) out.key = s.key
  if (typeof s.sort === 'string' && (sorts as readonly string[]).includes(s.sort) && s.sort !== 'last_used') out.sort = s.sort as CacheFilters['sort']
  const p = Number(s.page)
  if (Number.isInteger(p) && p > 1) out.page = p
  return out
}

export type GlobalRunsSearch = { scope?: 'active'; mine?: true; page?: number }

export function validateGlobalRuns(s: Record<string, unknown>): GlobalRunsSearch {
  const out: GlobalRunsSearch = {}
  if (s.scope === 'active') out.scope = 'active'
  if (s.mine === true || s.mine === 'true' || s.mine === '1') out.mine = true
  const p = Number(s.page)
  if (Number.isInteger(p) && p > 1) out.page = p
  return out
}
