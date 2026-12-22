package main

import (
	"context"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestResyncFrameAccessReuse(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, cfg)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	_, actor := resourceAccessScaleJoin(t, f, "Marker reuse", idgen.New("marker-")+"@example.test", "member", "scope-public")
	s := &server{store: openScaleServerTestStore(t, cfg), realtime: newRealtimeHub()}
	r := scaleRequest(ws, actor)
	start, err := s.readEventProjectionAuthority(r.Context(), ws)
	if err != nil || start.epoch == "" {
		t.Fatal("missing authority", err)
	}
	ctx := context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: start.version.WorkspaceID})
	policy, err := s.sharedEventPolicy(ctx, ws, start.version)
	if err != nil {
		t.Fatal(err)
	}
	identity := eventAccessCacheKey(start.version.WorkspaceID, actor.ID, nil)
	marker := domain.RealtimeEvent{Type: "workspace.resync_required", ID: "resync_reuse"}
	for _, mode := range []eventAccessMode{strictEventAccess, liveProjectAccess} {
		s.realtime = newRealtimeHub()
		cache := &s.realtime.rules.accesses
		if _, err := s.cachedDeliveryAccess(ctx, policy, start, actor.ID, nil, mode); err != nil {
			t.Fatal(err)
		}
		before := cache.bytes
		principals, checks := 0, 0
		observed := store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
				principals++
			}
			if strings.Contains(q, "SUM(revision)") && strings.Contains(q, "FROM workspace_states") && inResyncFrameValidation() {
				checks++
			}
		})
		frame, handled, err := s.sharedEventFrameOnce(r.WithContext(observed), marker)
		defer frame.Close()
		if err != nil || !handled || !frame.Visible() || principals != 0 || checks != 1 || len(cache.entries) != 1 || cache.bytes != before || cache.sources[policy] != 1 {
			t.Fatalf("mode=%d principals=%d checks=%d entries=%d bytes=%d/%d err=%v", mode, principals, checks, len(cache.entries), cache.bytes, before, err)
		}
		if mode == strictEventAccess {
			continue
		}
		control := identity
		control.resyncOnly = true
		other := control
		other.principal += "-other"
		cache.mu.Lock()
		_, strict := cache.lookup(identity, policy, start.epoch, nil, false)
		_, changed := cache.lookup(control, policy, start.epoch+"-other", nil, false)
		_, missing := cache.lookup(control, policy, "", nil, false)
		_, unrelated := cache.lookup(other, policy, start.epoch, nil, false)
		cache.mu.Unlock()
		if strict || changed || missing || unrelated {
			t.Fatal("identity or epoch boundary crossed")
		}
		if err := writer.RemoveMember(t.Context(), start.version.WorkspaceID, actor.ID); err != nil {
			t.Fatal(err)
		}
		if frame.Validate(ctx) == nil {
			t.Fatal("retained frame accepted after revocation")
		}
	}
}
