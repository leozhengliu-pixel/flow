package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestReleaseLinkVisibilityWork(t *testing.T) {
	repo, _ := scaleOwnedStore(t)
	data := repo.Bootstrap()
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	owner := data
	owner.ViewerRole = "owner"
	member := data
	member.ViewerRole = "member"
	guest := data
	guest.ViewerRole, guest.TeamMembers, guest.ViewerTeamIDs = "guest", nil, nil
	archived := owner
	now := time.Now()
	archived.Teams = slices.Clone(data.Teams)
	archived.Teams[0].ArchivedAt = &now
	selected := &domain.APIKey{TeamRestriction: "selected"}
	id := data.Issues[0].ID
	ids := slices.Repeat([]string{id, "missing"}, 500)
	for _, tc := range []struct {
		name      string
		actor     domain.Bootstrap
		key       *domain.APIKey
		requester *domain.Bootstrap
		queries   int
		visible   bool
	}{
		{"owner", owner, nil, nil, 0, true},
		{"member", member, nil, nil, 1, true},
		{"archived team", archived, nil, nil, 1, false},
		{"selected teams", owner, selected, nil, 1, false},
		{"restricted requester", owner, nil, &guest, 1, false},
		{"restricted actor", guest, nil, &owner, 1, false},
		{"two readers", member, nil, &member, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := 0
			ctx := WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, "SELECT i.id FROM issue_records i") {
					queries++
					if strings.Contains(query, "shared_issues") && !strings.Contains(query, "issue_ancestors") {
						t.Error("linked issues must be checked without walking every shared issue")
					}
				}
			})
			ctx, read := WithReleaseLinkRead(ctx)
			callback := view.coldReceiver().releaseLinkCallback(ctx, view.db, func(row *domain.Bootstrap) (string, error) {
				_, visible, err := read.Visible(*row, tc.key, tc.requester, ids)
				if err == nil && tc.queries > 0 {
					if visible == nil || visible[id] != tc.visible || visible["missing"] {
						t.Errorf("unexpected visibility %v", visible)
					}
					if view.MetadataWorkUsedForTesting() == 0 {
						t.Error("link work released before reply")
					}
				}
				return "", err
			})
			if _, err := callback(&tc.actor); err != nil || queries != tc.queries {
				t.Errorf("queries %d, want %d, err %v", queries, tc.queries, err)
			}
			if view.MetadataWorkUsedForTesting() != 0 || !slices.Equal(ids, slices.Repeat([]string{id, "missing"}, 500)) {
				t.Fatal("work retained or stored links changed")
			}
			if tc.queries > 0 {
				defer view.SetMetadataWorkLimitForTesting(1)()
				queries = 0
				if _, err := callback(&tc.actor); !errors.Is(err, ErrMetadataWorkBudget) || queries != 0 || view.MetadataWorkUsedForTesting() != 0 {
					t.Errorf("budget refusal: queries %d, err %v", queries, err)
				}
			}
		})
	}
}

func TestRecordKeyLookupUsesOneList(t *testing.T) {
	clause, args := bindBootstrapRecordKeys("record_key", []string{"a", "b"}, true)
	if clause != "record_key IN (?,?,?,?)" || len(args) != 4 {
		t.Errorf("clause %q with %d arguments", clause, len(args))
	}
}
