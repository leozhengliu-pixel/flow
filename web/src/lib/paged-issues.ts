/** The explicit false build is the temporary rollback. */
export function pagedIssuesEnabled() {
  return import.meta.env.VITE_PAGED_ISSUES !== 'false'
}
