// Search-param validators for pull request routes. They live apart from the
// pages so the router can use them without loading the (lazy) page code.
import type { MyPullsFilter, PullState } from '../../api/queries'

export type GlobalPullsSearch = { filter?: MyPullsFilter; state?: PullState }

export function validateGlobalPulls(s: Record<string, unknown>): GlobalPullsSearch {
  const out: GlobalPullsSearch = {}
  if (s.filter === 'authored' || s.filter === 'all') out.filter = s.filter
  if (typeof s.state === 'string' && ['closed', 'merged', 'all'].includes(s.state)) out.state = s.state as PullState
  return out
}

export type PullListSearch = { state?: PullState; q?: string; page?: number }

export function validatePullList(s: Record<string, unknown>): PullListSearch {
  const out: PullListSearch = {}
  if (typeof s.state === 'string' && ['open', 'closed', 'merged', 'all'].includes(s.state)) out.state = s.state as PullState
  if (typeof s.q === 'string' && s.q) out.q = s.q
  const p = Number(s.page)
  if (Number.isInteger(p) && p > 1) out.page = p
  return out
}

export type PullTab = 'conversation' | 'commits' | 'files'
export type PullSearch = { tab?: PullTab }

export function validatePull(s: Record<string, unknown>): PullSearch {
  return s.tab === 'commits' || s.tab === 'files' ? { tab: s.tab } : {}
}
