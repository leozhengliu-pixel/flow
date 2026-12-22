package main

import (
	"cmp"
	"sync"
	"time"

	"flow/api/internal/store"
)

// A request admitted from a SQL snapshot does not wait for the installed copy.
// Readers outside the request gate still use that copy, for example a directory
// sync, a chat delivery or a running agent. When the event about another
// server's change is lost, the request is the only one to see the newer
// revision. It leaves a note here, and the copy catches up in the background.

// workspaceCatchUpGrace is the time the event has to bring the copy up to date.
const workspaceCatchUpGrace = 200 * time.Millisecond

// After a refresh that did not help, the next note waits this long, doubled
// with every further one up to the maximum.
const (
	workspaceCatchUpRetry    = time.Second
	workspaceCatchUpRetryMax = 30 * time.Second
)

type workspaceCatchUps struct {
	mu      sync.Mutex
	pending map[string]*workspaceCatchUp
	// grace replaces workspaceCatchUpGrace. Only tests that need a copy to stay
	// behind set it, before the server takes requests.
	grace time.Duration
}

// workspaceCatchUp holds the first revision that is still to be checked and the
// highest one seen. Under steady writes the highest is always recent, and its
// event is about to arrive; checking that one would refresh for nothing.
type workspaceCatchUp struct {
	first, highest missingRevision
	running        bool // A timer or a refresh will look at the entry.
	failures       int
	notBefore      time.Time
}

type missingRevision struct {
	store.WorkspaceRevision
	seen time.Time
}

// noteWorkspaceBehind records that the workspace has to reach revision. It
// neither waits nor reads the database.
func (s *server) noteWorkspaceBehind(workspace string, revision store.WorkspaceRevision) {
	q, seen := &s.workspaceCatchUps, missingRevision{revision, time.Now()}
	q.mu.Lock()
	defer q.mu.Unlock()
	c := q.pending[workspace]
	if c == nil {
		if q.pending == nil {
			q.pending = map[string]*workspaceCatchUp{}
		}
		c = &workspaceCatchUp{}
		q.pending[workspace] = c
	}
	if c.running {
		if revision.After(c.highest.WorkspaceRevision) {
			c.highest = seen
		}
		return
	}
	c.first, c.highest = seen, seen
	s.scheduleCatchUpLocked(workspace, c)
}

// scheduleCatchUpLocked starts the entry's timer. The caller holds the lock.
func (s *server) scheduleCatchUpLocked(workspace string, c *workspaceCatchUp) {
	at := c.first.seen.Add(cmp.Or(s.workspaceCatchUps.grace, workspaceCatchUpGrace))
	if at.Before(c.notBefore) {
		at = c.notBefore
	}
	c.running = s.backgroundWork().afterFunc(time.Until(at), func() { s.catchUpWorkspace(workspace) }) != nil
}

// catchUpWorkspace refreshes the copy once if the event did not. The entry's
// timer runs it, so there is one per workspace.
func (s *server) catchUpWorkspace(workspace string) {
	q := &s.workspaceCatchUps
	q.mu.Lock()
	c := q.pending[workspace]
	first := c.first.WorkspaceRevision
	q.mu.Unlock()

	reached := s.store.InstalledCopyReached(workspace, first) || s.refreshBehindWorkspace(workspace, first)

	q.mu.Lock()
	defer q.mu.Unlock()
	if !reached {
		c.failures++
		c.notBefore = time.Now().Add(min(workspaceCatchUpRetry<<min(c.failures-1, 5), workspaceCatchUpRetryMax))
		c.running = false
		return
	}
	if s.store.InstalledCopyReached(workspace, c.highest.WorkspaceRevision) {
		delete(q.pending, workspace)
		return
	}
	c.first, c.failures, c.notBefore = c.highest, 0, time.Time{}
	s.scheduleCatchUpLocked(workspace, c)
}

// refreshBehindWorkspace uses the refresh that waiting requests share. One that
// was already running may have read the database before revision was committed.
func (s *server) refreshBehindWorkspace(workspace string, revision store.WorkspaceRevision) bool {
	lifetime := s.workerContext()
	for {
		asked := time.Now()
		load := s.startWorkspacePeerRefresh(workspace)
		select {
		case <-load.done:
		case <-lifetime.Done():
			return false
		}
		// A refresh also ends with an error when another image was installed
		// first. That image may well have the revision.
		if s.store.InstalledCopyReached(workspace, revision) {
			return true
		}
		if load.err != nil || !load.started.Before(asked) {
			return false
		}
	}
}
