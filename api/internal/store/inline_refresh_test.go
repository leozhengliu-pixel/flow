package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestInlineMembersRefreshOutcomes(t *testing.T) {
	for _, fieldScoped := range []bool{false, true} {
		for _, large := range []bool{false, true} {
			name := "full"
			if fieldScoped {
				name = "settings-field"
			}
			if large {
				name += "-large-member"
			}
			t.Run(name, func(t *testing.T) {
				f := journalScaleDatabase(t)
				workspace := f.data.Workspace.URLKey
				personID := idgen.New("sw31-person-")
				fresh := domain.User{ID: personID, Name: "Fresh member", DisplayName: "Fresh display", Active: true}
				if large {
					fresh.Name, fresh.DisplayName = strings.Repeat("fresh ", 1400), strings.Repeat("display ", 1000)
				}
				stale := fresh
				stale.Name, stale.DisplayName = "Old member", "Old display"
				member := domain.WorkspaceMember{User: stale, Role: "member", Status: "active", JoinedAt: time.Date(2026, 11, 13, 1, 2, 3, 0, time.UTC)}
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
					data.Users = append(data.Users, fresh)
					data.Members = []domain.WorkspaceMember{member}
					data.Settings["sw31-target"] = "before"
					data.Settings["sw31-untouched"] = map[string]any{"integer": 7, "nil": nil}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				repo, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				defer repo.releaseMetadataLogicalSources()
				native := scaleColdTeamNative(t, repo, workspace)
				native.Members = []domain.WorkspaceMember{member}
				scaleInstallNativeSource(t, repo, workspace, native)
				before, err := readMetadataStamp(t.Context(), f.db, workspace)
				if err != nil {
					t.Fatal(err)
				}
				var events []domain.RealtimeEvent
				repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
				ctx := t.Context()
				if fieldScoped {
					ctx = WithMetadataFields(ctx, "settings")
				}
				const event, aggregate = "application_policy.updated", "sw31-absent-aggregate"
				if err := repo.MutateWorkspaceScoped(ctx, workspace, event, aggregate, map[string]string{"value": "after"},
					MetadataRecordScope{Write: []RecordKey{{Kind: "settings", ID: "sw31-target"}}},
					func(data *domain.Bootstrap) error {
						data.Settings["sw31-target"] = "after"
						return nil
					}); err != nil {
					t.Fatal(err)
				}
				var members []domain.WorkspaceMember
				if err := json.Unmarshal(inlineWriterField(t, repo, workspace, "members"), &members); err != nil {
					t.Fatal(err)
				}
				if !fieldScoped {
					member.User = fresh
				}
				if !reflect.DeepEqual(members, []domain.WorkspaceMember{member}) {
					t.Fatal("persisted members changed outside the mutation field boundary")
				}
				if len(events) != 1 || events[0].Type != event || events[0].AggregateID != aggregate {
					t.Fatal("mutation did not publish one matching event", len(events))
				}
				after, err := readMetadataStamp(t.Context(), f.db, workspace)
				if err != nil || before.workspaceID != after.workspaceID || before.revision >= after.revision {
					t.Fatal("mutation did not advance its workspace revision", before, after, err)
				}
				scope := MetadataRecordScope{Fields: []string{"members", "settings"}}
				stored, found, err := repo.WorkspaceMetadataScoped(t.Context(), workspace, scope)
				if err != nil || !found || !reflect.DeepEqual(stored.Members, members) || stored.Settings["sw31-target"] != "after" || stored.Settings["sw31-untouched"] == nil {
					t.Fatal("inline mutation changed the installed members or settings", found, err)
				}
				if repo.WorkspaceMetadataDecodes() != 0 || repo.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("inline writer decoded the full workspace or retained work admission")
				}
			})
		}
	}
}

func TestInlineMembersBudgetAndCancellation(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var originalRoot []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_states WHERE workspace_key=?", workspace).Scan(&originalRoot); err != nil {
		t.Fatal(err)
	}
	before := domain.Bootstrap{Members: []domain.WorkspaceMember{{User: domain.User{ID: "sw31-user", Name: "before"}}}}
	after := before
	after.Members = []domain.WorkspaceMember{{User: domain.User{ID: "sw31-user", Name: strings.Repeat("large member ", 100000)}}}
	a, err := captureMetadataLogicalSource(t.Context(), before, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	b, err := captureMetadataLogicalSource(t.Context(), after, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	fieldNode := func(source *metadataLogicalSource) metadataLogicalNode {
		var result metadataLogicalNode
		if err := source.VisitFields(t.Context(), func(name string, node metadataLogicalNode) error {
			if name == "members" {
				result = node
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	aNode, bNode := fieldNode(a), fieldNode(b)
	for _, canceled := range []bool{false, true} {
		ctx := t.Context()
		if canceled {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		err = view.persistMetadataLogicalInlineField(ctx, tx, workspace, "members", aNode, bNode)
		_ = tx.Rollback()
		if canceled {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation changed to a different error: %v", err)
			}
		} else if !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatalf("oversized inline field exceeded explicit admission: %v", err)
		}
		if view.metadataResidency.work.used != 0 {
			t.Fatal("failed inline field retained work admission")
		}
		var unchanged []byte
		if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_states WHERE workspace_key=?", workspace).Scan(&unchanged); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(originalRoot, unchanged) {
			t.Fatal("failed inline field changed canonical root bytes")
		}
	}
}
