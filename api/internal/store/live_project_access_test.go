package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestLiveProjectAccessRevision(t *testing.T) {
	f, reader, ws := coldIncrementalFixture(t)
	writer := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	principal := f.data.Viewer.ID
	v, epoch, err := reader.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || epoch == "" {
		t.Fatal("missing initial authority", err)
	}
	src, err := reader.ReadEventPolicySource(ctx, ws, v)
	if err != nil {
		t.Fatal(err)
	}
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "other edit", nil); err != nil {
		t.Fatal(err)
	}
	now, e, err := reader.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || now.WorkspaceID != v.WorkspaceID || now.Metadata <= v.Metadata || e != epoch {
		t.Fatal("expected unrelated edit", err)
	}
	if _, err := reader.ResolveEventAccessFromSource(ctx, src, principal, nil); !errors.Is(err, ErrEventAccessStale) {
		t.Fatalf("strict replay accepted old source: %v", err)
	}

	func() {
		reader.metadataResidency.requireCoverage = false
		defer func() { reader.metadataResidency.requireCoverage = true }()
		if _, err := reader.ResolveLiveProjectAccess(ctx, src, v, epoch, principal, nil); !errors.Is(err, ErrEventAccessStale) {
			t.Fatalf("accepted a new revision without coverage: %v", err)
		}
		fresh, err := reader.ReadEventPolicySource(ctx, ws, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ResolveLiveProjectAccess(ctx, fresh, now, e, principal, nil); err != nil {
			t.Fatalf("strict compatible resolution: %v", err)
		}
	}()
	var principalReads int
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
			principalReads++
		}
	})
	got, err := reader.ResolveLiveProjectAccess(observed, src, v, epoch, principal, nil)
	if err != nil {
		t.Fatalf("unrelated project edit rejected: %v", err)
	}
	if principalReads != 1 || got.SourceVersion() != v || got.AuthzEpoch != epoch || got.PrincipalID != principal || got.policy.stamp.revision != now.Metadata || got.source != src {
		t.Fatalf("incorrect access binding or principal reads=%d", principalReads)
	}
	data := got.policy.metadata
	if len(data.Teams) == 0 || &data.Teams[0] != &src.metadata.Teams[0] || reflect.ValueOf(data.TeamSettings).Pointer() != reflect.ValueOf(src.metadata.TeamSettings).Pointer() {
		t.Fatal("retained a second team policy")
	}
	fresh, err := reader.ResolveEventAccess(ctx, ws, principal, nil)
	if err != nil || got.PermissionFingerprint() == "" || got.PermissionFingerprint() != fresh.PermissionFingerprint() || !reflect.DeepEqual(got.policy.metadata, fresh.policy.metadata) || got.CacheBytes() != fresh.CacheBytes() {
		t.Fatal("live principal or policy differs from fresh access", err)
	}
	if err := got.Validate(ctx); !errors.Is(err, ErrEventAccessStale) {
		t.Fatal("access incorrectly certified the old revision for replay", err)
	}
	if reader.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("access leaked metadata work")
	}
}

func TestLiveProjectAccessBinding(t *testing.T) {
	f, reader, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	v, epoch, err := reader.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || epoch == "" {
		t.Fatal("missing authority", err)
	}
	src, err := reader.ReadEventPolicySource(ctx, ws, v)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(source *EventPolicySource, version EventSourceVersion, e string) error {
		// A borrowed policy mistakenly labelled with the current revision must
		// never become the authority used to verify itself.
		bound := context.WithValue(ctx, eventPolicySourceKey{}, source)
		_, err := reader.ResolveLiveProjectAccess(bound, source, version, e, f.data.Viewer.ID, nil)
		return err
	}
	if err := resolve(src, v, epoch); err != nil {
		t.Fatal(err)
	}
	wrong := v
	wrong.Issues++
	if resolve(src, wrong, epoch) == nil || resolve(src, v, "") == nil || resolve(src, v, "next-"+epoch) == nil {
		t.Fatal("accepted mismatched authority")
	}
	later := *src
	later.version.Metadata++
	if resolve(&later, later.version, epoch) == nil {
		t.Fatal("accepted future revision")
	}
	foreign := *src
	foreign.store = f.SQLiteStore
	if resolve(&foreign, v, epoch) == nil {
		t.Fatal("accepted foreign policy")
	}
	drift := *src
	drift.metadata.Teams = slices.Clone(src.metadata.Teams)
	drift.metadata.Teams[0].Key += "-changed"
	if !errors.Is(resolve(&drift, v, epoch), ErrEventAccessStale) {
		t.Fatal("team display change accepted")
	}
	drift = *src
	drift.metadata.TeamSettings = nil
	if !errors.Is(resolve(&drift, v, epoch), ErrEventAccessStale) {
		t.Fatal("missing settings accepted")
	}
	drift = *src
	drift.metadata.Workspace.URLKey += "-wrong"
	if resolve(&drift, v, epoch) == nil {
		t.Fatal("incorrect namespace accepted")
	}

	if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
			t.Error(err)
		}
	}()
	if err := resolve(src, v, epoch); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("coverage gap accepted: %v", err)
	}
}

func TestLiveProjectAccessMember(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, _ := rotationMember(t, f, true)
	reader := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	v, epoch, err := reader.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || epoch == "" {
		t.Fatal("missing authority", err)
	}
	src, err := reader.ReadEventPolicySource(ctx, ws, v)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func() (EventAccess, error) { return reader.ResolveLiveProjectAccess(ctx, src, v, epoch, actor.ID, nil) }
	access, err := resolve()
	if err != nil || access.policy.metadata.Viewer.ID != actor.ID || access.policy.metadata.ViewerRole != "member" || len(access.policy.metadata.TeamMembers) == 0 {
		t.Fatal("missing live team member", err)
	}
	for _, status := range []string{"suspended", "active"} {
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status=? WHERE workspace_id=? AND user_id=?", status, v.WorkspaceID, actor.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := resolve(); !errors.Is(err, ErrAuthForbidden) || errors.Is(err, ErrEventAccessStale) != (status == "active") {
			t.Fatalf("member %s produced %v", status, err)
		}
	}
	now, e, err := reader.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || e == epoch {
		t.Fatal("membership epoch did not advance", err)
	}
	current, err := reader.ReadEventPolicySource(ctx, ws, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ResolveLiveProjectAccess(ctx, current, now, e, actor.ID, &domain.APIKey{ID: "ci-key-0", CreatorID: actor.ID}); err == nil {
		t.Fatal("accepted mismatched credential")
	}
	if _, err := reader.ResolveLiveProjectAccess(ctx, current, now, e, actor.ID, nil); err != nil {
		t.Fatal("restored member denied under current authority", err)
	}
}

func TestLiveProjectAccessDefaults(t *testing.T) {
	settings := func(v domain.TeamSettings) map[string]domain.TeamSettings {
		return map[string]domain.TeamSettings{"team": v}
	}
	sparse := settings(domain.TeamSettings{Access: "private", ParentTeamID: "parent"})
	native := settings(domain.TeamSettings{Access: "private", ParentTeamID: "parent", MembershipRestriction: "open", SettingsPermission: "allMembers", LabelPermission: "allMembers", MemberPermission: "allMembers"})
	if !sameProjectEventSettings(sparse, native, true) || sameProjectEventSettings(sparse, native, false) || sameProjectEventSettings(native, sparse, true) || sameProjectEventSettings(nil, map[string]domain.TeamSettings{}, true) {
		t.Fatal("incorrect default direction")
	}
	for _, field := range []string{"MembershipRestriction", "SettingsPermission", "LabelPermission", "MemberPermission", "ParentTeamID", "Access"} {
		row := native["team"]
		reflect.ValueOf(&row).Elem().FieldByName(field).SetString("different")
		if sameProjectEventSettings(sparse, settings(row), true) {
			t.Fatalf("accepted drift in %s", field)
		}
	}
	if sparse["team"].MembershipRestriction != "" || native["team"].MemberPermission != "allMembers" {
		t.Fatal("comparison mutated its inputs")
	}
}
