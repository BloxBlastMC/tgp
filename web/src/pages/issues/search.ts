// Search-param validators for issue routes. They live apart from the pages
// so the router can use them without loading the (lazy) page code.
import type { MyIssuesFilter } from '../../api/queries'

export type IssueStateFilter = 'open' | 'closed' | 'all'
export type GlobalIssuesSearch = { filter?: MyIssuesFilter; state?: IssueStateFilter }

export function validateGlobalIssues(s: Record<string, unknown>): GlobalIssuesSearch {
  const out: GlobalIssuesSearch = {}
  if (s.filter === 'created' || s.filter === 'all') out.filter = s.filter
  if (s.state === 'closed' || s.state === 'all') out.state = s.state
  return out
}

export type MilestonesSearch = { state?: 'closed' }

export function validateMilestones(s: Record<string, unknown>): MilestonesSearch {
  return s.state === 'closed' ? { state: 'closed' } : {}
}
