package main

import (
	"errors"
	"log"

	"flow/api/internal/store"
)

// With bounded metadata on, a workspace the store cannot serve (its installed
// image refused by the coverage check) fails every read of it with
// ErrBoundedMetadataCoverage. A background pass over all workspaces skips such
// a workspace and carries on with the others, as the legacy passes skip a
// workspace they cannot read: one workspace never stops the pass for the
// rest. The failure is logged once per pass and workspace (not on every
// tick) until the workspace passes again or leaves the catalog.
// skipUncoveredWorkspace reports whether err is a bounded coverage failure of
// workspace that pass skips; it logs the first one.
func (s *server) skipUncoveredWorkspace(pass, workspace string, err error) bool {
	if err == nil || s.store == nil || !s.store.BoundedMetadataEnabled() || !errors.Is(err, store.ErrBoundedMetadataCoverage) {
		return false
	}
	// Each marker needs its own identity for the workspace sweep.
	_, logged := s.coverageLogs.LoadOrStore([2]string{pass, workspace}, new(true))
	if !logged {
		log.Printf("%s: skipping workspace=%s until it is covered: %v", pass, workspace, err)
	}
	return true
}

// coveredWorkspacePassed records that pass served workspace again, so a later
// coverage failure is logged again.
func (s *server) coveredWorkspacePassed(pass, workspace string) {
	s.coverageLogs.Delete([2]string{pass, workspace})
}
