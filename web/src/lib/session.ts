import type { QueryClient, QueryKey } from '@tanstack/react-query'

/**
 * True for cached queries that belong to the signed-in account. Everything
 * except the public instance metadata and the session itself is account data.
 */
export function isAccountQuery(queryKey: QueryKey): boolean {
  return queryKey[0] !== 'meta' && queryKey[0] !== 'session'
}

/**
 * Drops every cached query that belongs to the previous account, so a
 * different user signing in on the same tab never sees it. Call on logout,
 * on session expiry, and before storing a new session.
 */
export function clearAccountData(qc: QueryClient) {
  qc.removeQueries({ predicate: (q) => isAccountQuery(q.queryKey) })
}
