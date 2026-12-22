package store

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitIncrementalFirstMember(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		if phase == projectSplitComplete {
			pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond)
			if err != nil || !pass.exhausted {
				t.Fatalf("compact remaining parents: %+v %v", pass, err)
			}
			splitDetailCompactPhase(t, f, phase)
		}
		actor, token := rotationMember(t, f, false)
		// Leave the user absent. Persist only the preferences so independent
		// normalizations compare exactly, including both default timestamps.
		at := time.Date(2026, 11, 15, 2, 3, 4, 567, time.UTC)
		settings, prefs := defaultUserSettings(actor.ID), defaultNotificationPreferences(actor.ID)
		settings.UpdatedAt, prefs.UpdatedAt = at, at
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, ws, "userSettings", actor.ID, settings)
		journalScalePut(t, tx, ws, "notificationPreferences", actor.ID, prefs)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		view := coldIncrementalReloadedView(t, f, ws)
		base, reason := view.captureColdPublishBase(ctx, ws)
		if base == nil {
			t.Fatal(reason)
		}
		defer base.release()
		writer := coldIncrementalReloadedView(t, f, ws)
		write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
		if err := editSummary(write, writer, ws, "first edit "+actor.ID, nil); err != nil {
			t.Fatal(err)
		}
		prepared, err := view.prepareColdPublication(ctx, base)
		if err != nil || prepared == nil {
			t.Fatalf("phase %d: %v", phase, err)
		}

		plan := prepared.plan
		if change := prepared.changes["users"]; change == nil || !slices.Equal(change.keys, []string{actor.ID}) {
			t.Fatal("missing new directory entry")
		}
		if !plan.patch["projects"] || plan.rebuild["projects"] || plan.part["projects"] || !slices.Equal(plan.keys["projects"], []string{summaryProjectID}) {
			t.Fatalf("phase %d: patch=%t rebuild=%t input=%t keys=%v user=%+v", phase, plan.patch["projects"], plan.rebuild["projects"], plan.part["projects"], plan.keys["projects"], prepared.state.records["users"][actor.ID])
		}
		prepared.close()
		if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
			t.Fatal(err)
		}
		coldIncrementalAssertExact(t, f, view, ws, "first member edit")
	}
}

func TestProjectSplitIncrementalDisplayReferences(t *testing.T) {
	ctx := t.Context()
	user := domain.User{ID: "missing", Name: "saved name"}
	projects := []domain.Project{
		{ID: "lead", Lead: &user},
		{ID: "creator", Creator: &user},
		{ID: "both", Lead: &user, Creator: &user},
		{ID: "scalar", CreatorID: user.ID},
		{ID: "comment", Comments: []domain.Comment{{ID: "comment-1", User: user}}},
		{ID: "other", Lead: &domain.User{ID: "Missing"}},
	}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	observed := 0
	if err := source.fields[field].Children(ctx, func(_ reflect.Value, project metadataLogicalNode) error {
		hit, err := projectReadsInsertedUser(ctx, project, projects[observed].ID, []string{user.ID})
		if err != nil {
			return err
		}
		if hit != (observed < 3) {
			t.Errorf("wrong match for %s", projects[observed].ID)
		}
		observed++
		return nil
	}); err != nil || observed != len(projects) {
		t.Fatal("incomplete display scan", err)
	}
}

func TestProjectSplitIncrementalDirectoryEvidence(t *testing.T) {
	ctx := t.Context()
	person := domain.User{ID: "next"}
	old := domain.User{ID: "original"}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: []domain.Project{{ID: "p", Creator: &person}}, Users: []domain.User{old}}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	for _, test := range []string{"first", "alias", "extra field", "recreate", "delete", "modified", "mixed-jump", "mixed-move", "mixed-recreate", "blob", "inline", "dependency"} {
		t.Run(test, func(t *testing.T) {
			before := &coldPublishState{records: map[string]map[string]coldPublishRecord{
				"users":    {old.ID: {version: 1}},
				"projects": {"p": {version: 1}},
			}, manifest: map[string]string{"projects": "array", "users": "array"}, manifestRows: true}
			after := &coldPublishState{records: map[string]map[string]coldPublishRecord{
				"users":    {old.ID: {version: 1}, person.ID: {version: 1, order: 1}},
				"projects": before.records["projects"],
			}, manifest: before.manifest, manifestRows: true}
			switch test {
			case "alias":
				before.records["users"] = map[string]coldPublishRecord{"alias": {version: 1}}
				after.records["users"] = map[string]coldPublishRecord{"alias": {version: 1}, person.ID: {version: 1, order: 1}}
			case "extra field":
				after.records["Users"] = map[string]coldPublishRecord{}
			case "recreate":
				after.records["users"][person.ID] = coldPublishRecord{version: 2}
			case "delete":
				delete(after.records["users"], old.ID)
			case "modified":
				after.records["users"][old.ID] = coldPublishRecord{version: 2}
			case "mixed-jump":
				after.records["users"][old.ID] = coldPublishRecord{version: 3}
			case "mixed-move":
				after.records["users"][old.ID] = coldPublishRecord{version: 2, order: 3}
			case "mixed-recreate":
				after.records["users"][old.ID] = coldPublishRecord{version: 2}
				after.records["users"][person.ID] = coldPublishRecord{version: 2, order: 1}
			case "blob":
				after.records["users"][person.ID] = coldPublishRecord{version: 1, physical: true}
			case "inline":
				after.occurrences = map[string][]byte{"projects": []byte("not a canonical occurrence")}
			case "dependency":
				after.occurrences = map[string][]byte{"issues": []byte("changed")}
			}
			keys, ok, err := compactProjectUserReaders(ctx, source, before, after, diffColdPublishStates(before, after))
			if err != nil || ok != (test == "first" || test == "modified") || ok && !slices.Equal(keys, []string{"p"}) {
				t.Fatalf("patch=%t keys=%v err=%v", ok, keys, err)
			}
		})
	}
}
