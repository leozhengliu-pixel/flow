package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) projectProofItem(src *EventSource) *domain.Project {
	if src.kind != "pulse" || src.event.Type != "project.updated" || src.recordVersion == "" || src.authzEpoch == "" || src.rules == nil || !s.store.BoundedMetadataEnabled() {
		return nil
	}
	item := src.rules.projects[src.event.AggregateID]
	if item == nil || item.ID != src.event.AggregateID || item.DescriptionOmitted || item.ProgressHistoryCompact || len(item.DependencyIDs) != 0 {
		return nil
	}
	if _, ok := realtimeValueBytes(reflect.ValueOf(item), store.ProjectEventProofBytes, 0); !ok {
		return nil
	}
	return item
}

// A concurrent edit may have moved both workspace counters without touching
// this project. Only a complete, dependency-free project can use this proof.
func (s *server) proveLiveProject(ctx context.Context, workspace string, src *EventSource) (bool, error) {
	proof, err := s.liveProjectProof(ctx, workspace, src)
	return proof != "", err
}

func (s *server) liveProjectProof(ctx context.Context, workspace string, src *EventSource) (string, error) {
	item := s.projectProofItem(src)
	if item == nil {
		return "", nil
	}
	// Compare the full typed value, including all fields omitted in summary mode.
	// SQL may rewrite the JSON layout. The store checks all keys and values.
	encoded, err := json.Marshal(item)
	if err != nil {
		return "", err
	}
	return s.store.ProveLiveProject(ctx, workspace, src.version.WorkspaceID, src.authzEpoch, item.ID, src.recordVersion, encoded)
}

func (s *server) validateLiveProject(ctx context.Context, src *EventSource, access store.EventAccess) error {
	if access.AuthzEpoch != src.authzEpoch || access.WorkspaceID != src.version.WorkspaceID || src.authzEpoch == "" {
		return errRealtimeProjectionStale
	}
	workspace := access.WorkspaceKey()
	read := func(ctx context.Context) (eventAuthority, error) {
		current, err := s.store.LinkedProjectEventCurrent(ctx, workspace, src.version.WorkspaceID, src.authzEpoch, src.event.AggregateID, src.recordVersion, src.projectRefs)
		if err != nil {
			return eventAuthority{}, err
		}
		if !current {
			return eventAuthority{}, errRealtimeProjectionStale
		}
		return eventAuthority{}, nil
	}
	// The key binds the entire proof, and the cohort is sealed before SQL.
	// An expired viewer cannot affect the other viewers in the cohort.
	var err error
	if s.realtime != nil {
		key, _ := json.Marshal([]string{workspace, src.version.WorkspaceID, src.authzEpoch, src.event.AggregateID, src.recordVersion})
		_, err = s.realtime.rules.projectReads.load(ctx, string(key)+src.projectReferenceKey(), read)
	} else {
		_, err = read(ctx)
	}
	if err != nil {
		return err
	}
	return s.validateForeignEpochsAndCredential(ctx, access)
}

var errProjectImageMissing = errors.New("project image cannot be verified")

// A peer may have committed before either SQL version sample. Never cache
// its older installed value under the new version, even for a stable head.
func (s *server) loadLiveProject(ctx context.Context, workspace string, src *EventSource) (bool, error) {
	if src.kind != "pulse" || src.event.Type != "project.updated" || src.authzEpoch == "" || !s.store.BoundedMetadataEnabled() {
		return false, nil
	}
	var item domain.Project
	var deps []domain.Project
	var refs []store.ProjectEventDependency
	var err error
	if durableEventReplay(ctx) {
		var ok bool
		item, deps, refs, ok, err = s.store.ReadLinkedProjectEvent(ctx, workspace, src.version.WorkspaceID, src.authzEpoch, src.event.AggregateID, src.recordVersion)
		if !ok || err != nil || len(refs) > 0 {
			return false, err
		}
	} else {
		item, deps, refs, src.recordVersion, err = s.store.ReadLiveProjectEvent(ctx, workspace, src.version.WorkspaceID, src.authzEpoch, src.event.AggregateID)
		if src.recordVersion == "" || err != nil {
			return false, err
		}
	}
	if !liveProjectFits(item) {
		return false, nil
	}
	snap := &store.PulseFeedSnapshot{Projects: append([]domain.Project{item}, deps...)}
	rules := newPulseRules(snap)
	cost, ok := realtimeValueBytes(reflect.ValueOf(rules), eventSourceCacheBytes-src.bytes, 0)
	if !ok {
		return false, nil
	}
	if len(refs) > 0 {
		n, ok := realtimeValueBytes(reflect.ValueOf(refs), eventSourceCacheBytes-src.bytes-cost, 0)
		if !ok {
			return false, nil
		}
		src.projectRefs = refs
		cost += n + len(src.projectReferenceKey())
		if cost > eventSourceCacheBytes-src.bytes {
			return false, nil
		}
	}
	src.bytes += cost
	src.pulse, src.rules = snap, rules
	return true, nil
}

// The live SQL read can only be shared by callers validating this exact
// immutable image. Late callers form another group. Do not cache the result.
func (s *server) validateChangedProject(ctx context.Context, source *EventSource, access store.EventAccess) error {
	workspace := access.WorkspaceKey()
	read := func(ctx context.Context) (eventAuthority, error) {
		if s.realtime != nil {
			const scratch = 2 << 20
			if !s.realtime.budget.acquire(scratch) {
				return eventAuthority{}, store.ErrEventSourceBudget
			}
			defer s.realtime.budget.release(scratch)
		}
		current, err := s.proveLiveProject(ctx, workspace, source)
		if err != nil {
			return eventAuthority{}, err
		}
		if !current {
			return eventAuthority{}, errRealtimeProjectionStale
		}
		return eventAuthority{}, nil
	}
	var err error
	if s.realtime != nil {
		key := fmt.Sprintf("image/%p/%s", source, workspace)
		_, err = s.realtime.rules.projectReads.load(ctx, key, read)
	} else {
		_, err = read(ctx)
	}
	if err != nil {
		return err
	}
	return s.validateForeignEpochsAndCredential(ctx, access)
}

// Version keys must separate simultaneous builds with the same root and
// different dependency images, even within one validation cohort.
func (src *EventSource) projectReferenceKey() string {
	if len(src.projectRefs) == 0 {
		return ""
	}
	b, _ := json.Marshal(src.projectRefs)
	return "/" + string(b)
}

// liveProjectFits checks a freshly decoded SQL row. History samples are
// contiguous structs, not independent allocations for every numeric field.
// Charge all allocated slots including spare capacity, keep the slice
// headers in the generic estimate and leave the shared cache charge intact.
func liveProjectFits(item domain.Project) bool {
	budget := store.ProjectEventProofBytes
	// Each point contains inline numbers and a time.Time. Reserve another
	// 32 bytes per slot for allocation rounding and the timestamp. Only UTC
	// timestamps are guaranteed not to retain a separate location.
	price := int(reflect.TypeFor[domain.ProjectProgressHistoryPoint]().Size()) + 32
	original := item
	for _, series := range []*[]domain.ProjectProgressHistoryPoint{
		&item.IssueCountHistory, &item.ScopeHistory, &item.CompletedScopeHistory,
		&item.InProgressScopeHistory, &item.ProgressHistory,
	} {
		if cap(*series) > budget/price {
			return false
		}
		for _, sample := range *series {
			if sample.Date.Location() != time.UTC {
				_, ok := realtimeValueBytes(reflect.ValueOf(original), store.ProjectEventProofBytes, 0)
				return ok
			}
		}
		budget -= cap(*series) * price
		*series = nil
	}
	_, ok := realtimeValueBytes(reflect.ValueOf(item), budget, 0)
	return ok
}
