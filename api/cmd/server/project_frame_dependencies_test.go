package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestProjectFrameDependencies(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	_, member := resourceAccessScaleJoin(t, f, "Project reader", idgen.New("dep-reader-")+"@example.test", "member", "scope-public")
	reader := openScaleServerTestStore(t, config)
	s := &server{store: reader, realtime: newRealtimeHub()}
	ctx := t.Context()
	const root = "scope-project"
	const dep = "scope-allowed-project"
	a, err := s.readEventAuthority(ctx, ws)
	if err != nil || a.epoch == "" {
		t.Fatal("authority", err)
	}
	policy, err := s.sharedEventPolicy(ctx, ws, a.version)
	if err != nil {
		t.Fatal(err)
	}
	access, err := s.cachedEventAccess(ctx, policy, a, member.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	rename := func(id, name string) {
		t.Helper()
		got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"name": name}, ws, http.StatusOK)
		if got.ID != id || got.Name != name {
			t.Fatal("rename failed")
		}
	}
	rename(root, "Renamed on writer")
	event := domain.RealtimeEvent{ID: "deps-lag", Type: "project.updated", AggregateID: root, Payload: json.RawMessage("{}")}
	calls := 0
	measured := store.WithSQLStatementObserver(ctx, func(string) { calls++ })
	src, err := s.eventSourceForDelivery(measured, ws, event, a, policy)
	if err != nil {
		t.Fatal("delayed source", err)
	}
	if !src.projectProof || calls != 3 {
		t.Fatalf("delayed proof=%v SQL=%d", src.projectProof, calls)
	}
	frame, err := ProjectEvent(ctx, src, access)
	defer frame.Close()
	if err != nil || !frame.Visible() {
		t.Fatal("not visible", err)
	}
	var body struct {
		Entity domain.Project `json:"entity"`
	}
	got, err := frame.Event()
	if err != nil || got.Type != event.Type || json.Unmarshal(got.Payload, &body) != nil || body.Entity.Name != "Renamed on writer" || !slices.Equal(body.Entity.DependencyIDs, []string{dep}) || !slices.Equal(body.Entity.TeamIDs, []string{"scope-public"}) {
		t.Fatalf("wrong projection err=%v dependencies=%v teams=%v", err, body.Entity.DependencyIDs, body.Entity.TeamIDs)
	}
	before := calls
	if err := frame.Validate(measured); err != nil || calls != before+1 {
		t.Fatalf("validation SQL=%d err=%v", calls-before, err)
	}
	t.Logf("dependency build SQL=%d validation SQL=%d", before, calls-before)
	version, deleted, err := reader.RecordVersion(ctx, ws, store.RecordKey{Kind: "projects", ID: root})
	if err != nil || deleted || version != src.recordVersion {
		t.Fatal("root version", err)
	}
	replay := context.WithValue(ctx, eventDeliverySuppressKey{}, true)
	unbound := &EventSource{kind: "pulse", event: event, version: a.version, authzEpoch: a.epoch, recordVersion: version}
	if ok, err := s.loadLiveProject(replay, ws, unbound); err != nil || ok {
		t.Fatalf("unbound dependency image accepted ok=%v err=%v", ok, err)
	}
	if len(src.projectRefs) != 2 || src.projectRefs[0].ID != dep || src.projectRefs[1].ID != "scope-hidden-project" || !slices.Equal(src.rules.projects[root].DependencyIDs, []string{dep, "scope-hidden-project"}) {
		t.Fatal("viewer projection mutated the shared references")
	}
	// The same head on a lagging replica must use the same bounded proof.
	now, err := s.readEventAuthority(ctx, ws)
	if err != nil || now.epoch != a.epoch {
		t.Fatal("unexpected epoch change", err)
	}
	currentPolicy, err := s.sharedEventPolicy(ctx, ws, now.version)
	if err != nil {
		t.Fatal(err)
	}
	calls = 0
	current, err := s.eventSourceForDelivery(measured, ws, event, now, currentPolicy)
	if err != nil || !current.pulseBehind || !current.projectProof || !slices.Equal(current.projectRefs, src.projectRefs) || calls != 3 {
		t.Fatalf("linked peer image SQL=%d err=%v", calls, err)
	}
	if _, err := s.eventSourceForDelivery(replay, ws, event, now, currentPolicy); !errors.Is(err, errProjectImageMissing) {
		t.Fatalf("replay used a live reference: %v", err)
	}
	// Change only the private reference in a copy. The original frame must
	// remain valid. Both dependencies participate in validation.
	changed := slices.Clone(src.projectRefs)
	changed[1].Version++
	if ok, err := reader.LinkedProjectEventCurrent(ctx, ws, now.version.WorkspaceID, now.epoch, root, version, changed); err != nil || ok {
		t.Fatal("private version not checked", err)
	}
	if err := frame.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	rename(dep, "Changed dependency")
	after, deleted, err := reader.RecordVersion(ctx, ws, store.RecordKey{Kind: "projects", ID: root})
	if err != nil || deleted || after != version {
		t.Fatal("root changed", err)
	}
	if err := frame.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("dependency change accepted: %v", err)
	}

	// Interleave another commit after the canonical root read but before
	// reading its dependencies. A mixed image cannot pass final validation.
	changedRoot := false
	raced := store.WithSQLStatementObserver(ctx, func(q string) {
		if !changedRoot && strings.Contains(q, "SELECT v.record_key,v.version,CASE") {
			changedRoot = true
			rename(root, "Replaced between source reads")
		}
	})
	item, _, refs, observed, err := reader.ReadLiveProjectEvent(raced, ws, a.version.WorkspaceID, a.epoch, root)
	if err != nil || !changedRoot || observed != version || item.Name != "Renamed on writer" {
		t.Fatalf("root version and image separated: changed=%t version=%s err=%v", changedRoot, observed, err)
	}
	if ok, err := reader.LinkedProjectEventCurrent(ctx, ws, a.version.WorkspaceID, a.epoch, root, observed, refs); err != nil || ok {
		t.Fatalf("mixed root accepted: %v", err)
	}
	if _, _, _, ok, err := reader.ReadLinkedProjectEvent(ctx, ws, a.version.WorkspaceID, a.epoch, root, ""); err != nil || ok {
		t.Fatalf("replay accepted an empty version: %v", err)
	}
	if _, _, _, stale, err := reader.ReadLiveProjectEvent(ctx, ws, a.version.WorkspaceID, a.epoch+"x", root); err != nil || stale != "" {
		t.Fatalf("old epoch acquired a project version: %v", err)
	}
}
