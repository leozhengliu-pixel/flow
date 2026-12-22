package store

// InstalledProjectEvent reports only a positive receipt for this exact
// local publication. A negative result requires a separate freshness check.
// It neither consults SQL nor establishes the absence of later peer writes.
func (s *SQLiteStore) InstalledProjectEvent(workspace, eventID string) bool {
	r := s.metadataResidency
	if r == nil || workspace == "" || eventID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	return source != nil && source.projectEventID == eventID && source.Stamp().revision >= 0 && !source.behind.Load()
}
