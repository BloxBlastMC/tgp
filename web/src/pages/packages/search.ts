// Search-param validator for the package image route, kept apart from the
// (lazy) page so the router can use it without loading the page.
export function validatePackageImage(s: Record<string, unknown>): { name?: string } {
  return typeof s.name === 'string' && s.name ? { name: s.name } : {}
}
