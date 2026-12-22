package store

// acceptInsertedProject runs after accept has checked the individual
// versions and recorded this transaction's keys, in either row order.
// Only an interval that will check the final content versions in SQL can
// distinguish a parent edit from a missing progress delta.
func (p *projectChangeProof) acceptInsertedProject(id string, seen map[RecordKey]bool) bool {
	if p.before.projectPhase != projectSplitComplete || !validProjectChildID(id) {
		return false
	}
	key := projectSplitProgressKey(id)
	parent, progress := p.latest[RecordKey{"projects", id}], p.latest[key]
	if parent == 1 || !p.verifyFinalContent {
		return seen[key] && parent == progress
	}
	// The first transaction established (1,1). Each subsequent parent
	// advances by one. Its progress either advances with it or keeps the
	// previous version, which remains in latest for checkContentVersions.
	return progress > 0 && (progress < parent || progress == parent && seen[key])
}
