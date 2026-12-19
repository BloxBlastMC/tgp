// Search-param validator for the releases route, kept apart from the (lazy)
// page so the router can use it without loading the page.
export function validateReleases(s: Record<string, unknown>): { page?: number } {
  const p = Number(s.page)
  return Number.isInteger(p) && p > 1 ? { page: p } : {}
}
