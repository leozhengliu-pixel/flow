package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitDisplayCodec(t *testing.T) {
	const id = "member-<>中"
	for _, lead := range []string{"", id} {
		for _, refs := range []projectSplitDisplayRefs{
			{leadID: lead},
			{leadID: lead, creatorID: id, explicitID: true},
			{leadID: lead, creatorID: id, creator: true},
			{leadID: lead, creatorID: id, creator: true, explicitID: true},
		} {
			for mask := range 64 {
				m := projectSplitCompactMarker{mask: byte(mask), serial: ^uint64(0)}
				m.shape.comments, m.shape.revisionsNil, m.shape.milestones = 1, true, 3
				raw, err := refs.encode(m)
				if err != nil {
					t.Fatal(err)
				}
				got, marker, err := decodeProjectSplitDisplay(raw)
				if err != nil || got != refs || marker != m {
					t.Fatalf("role or progress flags changed at mask %d: %v", mask, err)
				}
			}
		}
	}
	for _, d := range []projectSplitDisplayRefs{{creator: true}, {creatorID: "x"}, {leadID: "x\x00"}, {creatorID: strings.Repeat("x", 192), explicitID: true}} {
		if _, err := d.encode(projectSplitCompactMarker{}); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("invalid identity: %v", err)
		}
	}
	wire, err := (projectSplitDisplayRefs{leadID: id}).encode(projectSplitCompactMarker{})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		strings.Replace(string(wire), "v2:", "v1:", 1),
		strings.Replace(string(wire), "leadId", "LeadId", 1),
		`{"leadId":"other",` + string(wire[1:]),
		`{"extra":1,` + string(wire[1:]),
		`{"creatorId":"other",` + string(wire[1:]),
		string(wire[:len(wire)-1]),
	} {
		if _, _, err := decodeProjectSplitDisplay([]byte(raw)); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("invalid projection: %v", err)
		}
	}
}

// One connection and one repeatable snapshot. Keep the previous embedded
// display readable even if the next storage format cannot represent it.
func TestProjectSplitDisplayScan(t *testing.T) {
	lead := domain.User{ID: "display-one", DisplayName: "Alice", Active: true, AppTeamIDs: []string{"selected", "other"}}
	erased := domain.DeletedUserIdentity("display-two")
	p := domain.Project{ID: "parent", Lead: &lead, Creator: &erased, CreatorID: erased.ID}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	splitDetailCompactPhase(t, f, projectSplitReadRows)
	set := func(u domain.User) {
		t.Helper()
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "users", u.ID, u)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(valid bool) {
		t.Helper()
		before := projectCompactData(t, f, p.ID)
		head := scaleHead(t, f)
		c := ProjectSplitChange{w.URLKey, w.ID, projectSplitReadRows, projectSplitCompact}
		err := f.verifyProjectSplitFinal(ctx, c)
		if valid && err != nil || !valid && !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("valid=%v scan=%v", valid, err)
		}
		if !bytes.Equal(before, projectCompactData(t, f, p.ID)) || head != scaleHead(t, f) {
			t.Fatal("verification changed the source")
		}
		if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.phase != projectSplitReadRows {
			t.Fatalf("phase changed: %+v %v", state, err)
		}
	}
	set(lead)
	check(false)
	set(erased)
	check(true)
	renamed := lead
	renamed.DisplayName = "Carol"
	set(renamed)
	check(false)
	set(lead)
	privileged := erased
	privileged.Email = "old@example.test"
	set(privileged)
	check(false)
	set(erased)
	check(true)
}

func TestProjectSplitDisplayPreflight(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	user := domain.User{ID: "display-child", Name: "old", DisplayName: "display"}
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, ws, "users", user.ID, user)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	read, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	raw, err := json.Marshal(user)
	if err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, roles string) error {
		part := projectSplitExactTestPart("{" + exactParentRequired + "," + roles + "}")
		index, err := projectSplitCompactHeader(ctx, part, "p", projectSplitCompact)
		if err != nil {
			return err
		}
		return checkProjectSplitDisplay(ctx, read, ws, index, projectSplitCompactMarker{})
	}
	for _, input := range []string{
		`"creatorId":"missing-pointer"`,
		`"creator":` + string(raw),
		`"creatorId":"display-child","lead":` + string(raw) + `,"creator":` + string(raw),
	} {
		if err := check(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	for _, input := range []string{
		`"creatorId":"other","creator":` + string(raw),
		`"creatorId":"\ud800"`,
		`"creatorId":""`,
		`"lead":null`,
		`"lead":{"id":""}`,
		`"lead":{"id":"display-child","other":1}`,
		`"lead":{"ID":"other",` + string(raw[1:]),
		`"lead":{"\u0069d":"display-child",` + string(raw[1:]),
		`"lead":{"future":1,` + string(raw[1:]),
	} {
		if err := check(ctx, input); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("accepted or misclassified role: %v", err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := check(cancelled, `"creatorId":"person"`); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// Inline workspaces can have duplicate directory entries. A stale
// embedded value equal to the first entry must still fail.
func TestProjectSplitDisplayInline(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	old := domain.User{ID: "display-person", DisplayName: "first"}
	current := domain.User{ID: old.ID, DisplayName: "final"}
	tx := projectSplitTx(t, f)
	before := domain.Bootstrap{Workspace: f.data.Workspace, Users: append([]domain.User(nil), f.data.Users...)}
	after := domain.Bootstrap{Workspace: f.data.Workspace, Users: append(append([]domain.User(nil), before.Users...), old, current)}
	if _, err := f.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	read, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	if inline, err := metadataFieldStoredInline(ctx, read, f.dialect, ws, "users"); err != nil || !inline {
		t.Fatalf("expected inline users: %v", err)
	}
	for i, user := range []domain.User{current, old} {
		raw, err := json.Marshal(domain.Project{ID: "p", Lead: &user, Creator: &user})
		if err != nil {
			t.Fatal(err)
		}
		index, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(string(raw)), "p", projectSplitCompact)
		if err != nil {
			t.Fatal(err)
		}
		err = checkProjectSplitDisplay(ctx, read, ws, index, projectSplitCompactMarker{})
		if i == 0 && err != nil || i == 1 && !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("inline candidate %d: %v", i, err)
		}
	}
}
