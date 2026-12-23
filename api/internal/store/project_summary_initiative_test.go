package store

import (
	"flow/api/internal/domain"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The missing creator is normalized against the workspace viewer, both
// when a generation is first loaded and when a new viewer is installed.
func TestProjectScopedSummaryInitiativeCreator(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	creator := func(v *SQLiteStore) string {
		data := scaleColdTeamNative(t, v, ws)
		for _, i := range data.Initiatives {
			if i.ID == "ci-initiative-0" {
				return i.Creator.ID
			}
		}
		t.Fatal("missing initiative")
		return ""
	}
	if creator(view) != f.data.Viewer.ID || creator(coldIncrementalReloadedView(t, f, ws)) != f.data.Viewer.ID {
		t.Fatal("initial default creator")
	}
	write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
	calls := 0
	if err := editSummary(write, view, ws, "edit without switching", func(*domain.Bootstrap) error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	state, err := view.WorkspacePeerState(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	expected := creator(coldIncrementalReloadedView(t, f, ws))
	stored := creator(view)
	t.Logf("calls=%d current=%t freshUsesActor=%t installedUsesActor=%t", calls, state.Current, expected == actor.ID, stored == actor.ID)
	if calls != 1 || expected != f.data.Viewer.ID {
		t.Fatal("summary edit changed the default creator")
	}
	if state.Current && stored != expected {
		t.Error("certified source changed the default creator")
	}
	if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if creator(view) != expected {
		t.Fatal("creator after catch-up differs from full reload")
	}
}

func TestProjectScopedSummaryCreatorEvidence(t *testing.T) {
	for _, mode := range []string{"repeat", "large", "overflow", "unproven", "join"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f, _, ws := coldIncrementalFixture(t)
			owner := f.data.Viewer
			if mode == "overflow" || mode == "large" {
				if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.initiatives", "", nil, func(b *domain.Bootstrap) error {
					if mode == "large" {
						for i := range 6 {
							id := fmt.Sprintf("explicit-%d", i)
							b.Initiatives = append(b.Initiatives, domain.Initiative{ID: id, Name: id, Creator: owner, Description: strings.Repeat("a", 48<<10), LabelIDs: []string{}})
						}
						return nil
					}
					for i := range 17 {
						id := fmt.Sprintf("default-%d", i)
						b.Initiatives = append(b.Initiatives, domain.Initiative{ID: id, Name: id, LabelIDs: []string{}})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			a, token := rotationMember(t, f, mode != "join")
			b, tokenB := rotationMember(t, f, true)
			view := coldIncrementalReloadedView(t, f, ws)
			read := func(v *SQLiteStore) []domain.Initiative { return scaleColdTeamNative(t, v, ws).Initiatives }
			if mode == "unproven" {
				// A fresh encoding of normalized values cannot distinguish an
				// explicit creator from a default inherited from the old viewer.
				old, err := view.retainMetadataLogicalSource(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				defer old.Release()
				next, err := old.Fork(ctx, domain.Bootstrap{}, domain.Bootstrap{Initiatives: read(view)}, MetadataRecordScope{Fields: []string{"initiatives"}}, old.Stamp())
				if err != nil {
					t.Fatal(err)
				}
				view.installLogicalCandidate(ws, next, old, nil)
			}
			for i, actor := range []domain.User{a, b, a} {
				if mode != "repeat" && i > 0 {
					break
				}
				session := token
				if i == 1 {
					session = tokenB
				}
				c := WithProjectResourceSession(summaryEditContext(ctx, actor), session, allowProjectFixtureMethod)
				calls := 0
				if err := editSummary(c, view, ws, fmt.Sprintf("edit %d", i), func(*domain.Bootstrap) error { calls++; return nil }); err != nil {
					t.Fatal(err)
				}
				state, err := view.WorkspacePeerState(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				fresh := coldIncrementalReloadedView(t, f, ws)
				expected := read(fresh)
				if len(expected) < 2 || expected[0].Creator.ID != owner.ID || expected[1].Creator.ID != owner.ID {
					t.Fatal("incorrect creator fixture")
				}
				if mode == "join" {
					live := scaleColdTeamNative(t, view, ws)
					_, hasSettings := live.UserSettings[actor.ID]
					_, hasPreferences := live.NotificationPreferences[actor.ID]
					t.Logf("join current=%t settings=%t preferences=%t", state.Current, hasSettings, hasPreferences)
					if state.Current && (!hasSettings || !hasPreferences) {
						t.Error("certified first edit missing default fields")
					}
				}
				t.Logf("mode=%s iteration=%d current=%t calls=%d records=%d", mode, i, state.Current, calls, len(expected))
				if calls != 1 || state.Current != (mode != "join") {
					t.Error("incorrect publication evidence")
				}
				if state.Current && !reflect.DeepEqual(read(view), expected) {
					t.Error("certified initiative projection differs from a fresh load")
				}
				if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(read(view), expected) {
					t.Fatal("initiative projection after recovery")
				}
				if mode == "join" {
					live := scaleColdTeamNative(t, view, ws)
					if live.UserSettings[actor.ID].UserID != actor.ID || live.NotificationPreferences[actor.ID].UserID != actor.ID {
						t.Fatal("incomplete new member after recovery")
					}
				}
			}
		})
	}
}

func TestProjectScopedSummaryCreatorMemo(t *testing.T) {
	for _, test := range []struct {
		name       string
		start, end int64
		keep       bool
	}{
		{"before", 0, 10, true}, {"after", 20, 21, true}, {"overlap", 9, 11, false}, {"inside", 15, 16, false}, {"tail", 19, 22, false}, {"replace", 0, 40, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage := &metadataLogicalStorage{}
			frame := metadataLogicalNode{source: storage, offset: 10, size: 10}
			frame.rememberInitiativeDefaults(initiativeCreatorDefaults{count: 1, ordinals: [16]int{4}})
			other := frame
			other.offset++
			if other.initiativeCreatorDefaults() != nil {
				t.Fatal("reused proof at a different offset")
			}
			other = frame
			other.size++
			if other.initiativeCreatorDefaults() != nil {
				t.Fatal("reused proof at a different size")
			}
			storage.pendingMu.Lock()
			storage.dropFrameMemo(test.start, test.end)
			storage.pendingMu.Unlock()
			got := frame.initiativeCreatorDefaults()
			if (got != nil) != test.keep || got != nil && (got.count != 1 || got.ordinals[0] != 4) {
				t.Fatal("incorrect default-creator memo invalidation")
			}
		})
	}
}
