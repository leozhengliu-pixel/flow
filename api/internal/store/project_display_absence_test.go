package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func displayAbsenceStates(projects []domain.Project, user string) (*coldPublishState, *coldPublishState) {
	rows := make(map[string]coldPublishRecord, len(projects))
	for i, project := range projects {
		rows[project.ID] = coldPublishRecord{order: int64(i), version: 1}
	}
	state := func(version int64) *coldPublishState {
		return &coldPublishState{
			manifestRows: true,
			manifest:     map[string]string{"users": "array", "projects": "array"},
			records: map[string]map[string]coldPublishRecord{
				"users":    {user: {version: version}},
				"projects": rows,
			},
		}
	}
	return state(1), state(2)
}

func TestProjectDisplayAbsenceReads(t *testing.T) {
	ctx := t.Context()
	previous := metadataLogicalSpoolCounting.Swap(true)
	defer metadataLogicalSpoolCounting.Store(previous)
	measure := func(count int) (int64, int64) {
		t.Helper()
		user := domain.User{ID: "member", Name: "old"}
		projects := documentPointProjects(count, 1, time.Unix(1234, 0).UTC())
		projects[0].CreatorID = user.ID
		projects[1].Comments = []domain.Comment{{User: user}}
		data := domain.Bootstrap{Projects: projects, Users: []domain.User{user}}
		base, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
		if err != nil {
			t.Fatal(err)
		}
		defer base.Release()
		index, err := buildDocumentProjectIndex(ctx, base, nil, nil, true)
		if err != nil || index == nil {
			t.Fatal("missing index", err)
		}
		before, after := displayAbsenceStates(projects, user.ID)
		start := metadataLogicalSpoolReadCalls.Load()
		keys, exact, err := compactProjectUserReaders(ctx, base, before, after, diffColdPublishStates(before, after))
		plan := metadataLogicalSpoolReadCalls.Load() - start
		if err != nil || !exact || len(keys) != 0 {
			t.Fatalf("unexpected readers %v exact=%t err=%v", keys, exact, err)
		}
		data.Users[0].Name = "new"
		next, err := metadataLogicalReplaceFields(ctx, base, data, []string{"users"})
		if err != nil {
			t.Fatal(err)
		}
		defer next.Release()
		start = metadataLogicalSpoolReadCalls.Load()
		updated, err := buildDocumentProjectIndex(ctx, next, nil, nil, true)
		display := metadataLogicalSpoolReadCalls.Load() - start
		field, _, _ := metadataLogicalField("users")
		want, ok := coldFrameKeyOf(next.fields[field])
		if err != nil || updated != index || !ok || !updated.checkedDisplay(want) || !updated.display.Load().current {
			t.Fatal("missing proof for new user directory", err)
		}
		return plan, display
	}
	p, d := measure(40)
	q, e := measure(240)
	t.Logf("plan reads=%d/%d display reads=%d/%d", p, q, d, e)
	if q > p+64 || e > d+64 {
		t.Fatal("user directory change reread unrelated project bodies")
	}
}

func TestProjectDisplayAbsenceIsolation(t *testing.T) {
	ctx := t.Context()
	user := domain.User{ID: "member", Name: "old"}
	projects := documentPointProjects(4, 1, time.Unix(1234, 0).UTC())
	projects[1].Lead = &user
	projects[2].Creator = &user
	projects[3].CreatorID = user.ID
	data := domain.Bootstrap{Projects: projects, Users: []domain.User{user}}
	base, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer base.Release()
	prior, err := buildDocumentProjectIndex(ctx, base, nil, nil, true)
	if err != nil || prior == nil || prior.display.Load() == nil || !prior.display.Load().current {
		t.Fatal("missing current display", err)
	}
	before, after := displayAbsenceStates(projects, user.ID)
	changes := diffColdPublishStates(before, after)
	check := func(source *metadataLogicalSource, ids ...string) {
		t.Helper()
		keys, exact, err := compactProjectUserReaders(ctx, source, before, after, changes)
		if err != nil || !exact || !slices.Equal(keys, ids) {
			t.Fatalf("readers %v want %v exact=%t err=%v", keys, ids, exact, err)
		}
	}
	check(base, projects[1].ID, projects[2].ID)
	// A link-only patch omits both display pointers. The actual replacement
	// at the same ordinal and ID now has a lead, and the directory changed.
	projects[0].Lead = &user
	data.Users[0].Name = "new"
	projects[1].Lead, projects[2].Creator = &data.Users[0], &data.Users[0]
	next, err := metadataLogicalReplaceFields(ctx, base, data, []string{"users", "projects"})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	partial := domain.Project{ID: projects[0].ID, Resources: projects[0].Resources}
	patches := []residentRecordChange{{field: "projects", ordinal: 0, after: partial}}
	idx, err := buildDocumentProjectIndex(ctx, next, prior, patches, true)
	if err != nil || idx == nil || idx.display.Load() == nil || idx.display.Load().current {
		t.Fatal("partial patch hid a stale display", err)
	}
	check(next, projects[0].ID, projects[1].ID, projects[2].ID)
	check(base, projects[1].ID, projects[2].ID)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := compactProjectUserReaders(cancelled, base, before, after, changes); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation", err)
	}
	// The same length and valid keys are insufficient if the order differs.
	before.records["projects"][projects[0].ID] = coldPublishRecord{order: 5, version: 1}
	if _, exact, err := compactProjectUserReaders(ctx, base, before, after, changes); err != nil || exact {
		t.Fatal("accepted a different recovery order", err)
	}
}
