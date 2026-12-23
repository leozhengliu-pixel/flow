package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// On a lagging peer, advancing metadata would otherwise require another
// SQL policy snapshot even on a principal cache hit. Keep the old binding
// intact and prove the current project independently of that metadata.
func (s *server) cachedProjectFrame(r *http.Request, event domain.RealtimeEvent, now eventAuthority, key *domain.APIKey) (EventFrame, bool, error) {
	ctx, workspace := r.Context(), workspaceKey(r)
	identity := eventAccessCacheKey(now.version.WorkspaceID, authUser(r).ID, key)
	cache := &s.realtime.rules.accesses
	cache.mu.Lock()
	entry := cache.entries[identity]
	cache.mu.Unlock()
	if !entry.projectOnly || entry.access.WorkspaceKey() != workspace || !entry.access.MatchesCredential(key) {
		return EventFrame{}, false, nil
	}
	access, err := entry.access.ForSource(entry.source, now.epoch)
	prior := access.SourceVersion()
	if err != nil || prior.WorkspaceID != now.version.WorkspaceID || prior.Metadata >= now.version.Metadata || prior.Issues > now.version.Issues {
		return EventFrame{}, false, nil
	}
	// Preserve the installed path for exact images, including projects
	// larger than the bounded SQL proof can represent.
	read, ok, err := s.store.BeginPulseSourceRead(ctx, workspace)
	if err != nil || !ok {
		return EventFrame{}, false, nil
	}
	exact := read.MatchesEventMetadata(now.version)
	read.Close()
	if exact {
		return EventFrame{}, false, nil
	}

	// Separate deliveries that observed a newer head, even if the policy
	// entry and event are unchanged. Never populate the replay cache.
	current := (&EventSource{event: event, version: now.version, authzEpoch: now.epoch}).cacheKey()
	source, err := s.realtime.rules.sources.load(ctx, "project-peer/"+current, func() (*EventSource, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		release, err := acquireRealtimeWork(ctx, s.realtime.budget, 2<<20)
		if err != nil {
			return nil, err
		}
		defer release()
		input := eventSourceBuildInput{epoch: now.epoch, expected: &prior, projectPolicy: entry.source}
		return s.buildChangedProject(ctx, workspace, event, input)
	})
	if errors.Is(err, errLiveEventSourceStale) || errors.Is(err, store.ErrEventSourceBudget) {
		return EventFrame{}, false, nil
	}
	if err != nil {
		return EventFrame{}, true, err
	}
	// A different viewer may have built this image with a policy from
	// another revision in this epoch. Rebind only the label, retaining
	// our own principal and grants. Never undercharge our projection.
	if source.policy.Bytes() < entry.source.Bytes() {
		return EventFrame{}, false, nil
	}
	access, err = access.ForSource(source.policy, now.epoch)
	if err != nil {
		return EventFrame{}, true, err
	}
	frame, err := ProjectEvent(ctx, source, access)
	if errors.Is(err, store.ErrEventSourceBudget) {
		frame.Close()
		return EventFrame{}, false, nil
	}
	if err == nil {
		err = frame.Validate(ctx)
	}
	if err != nil {
		frame.Close()
	}
	return frame, true, err
}
