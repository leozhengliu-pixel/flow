package store

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"flow/api/internal/domain"
)

func issueStatusFamily(t *testing.T, bounded bool, descriptions []string) (*SQLiteStore, string, []domain.Issue) {
	t.Helper()
	f, parent := scaleIssuePersistenceFixture(t, nil, nil)
	ws := f.data.Workspace.URLKey
	parent.Project = nil
	family := []domain.Issue{parent}
	for i, description := range descriptions {
		child := parent
		child.ID, child.Number = fmt.Sprintf("child-%04d", i), i+2
		child.Identifier = fmt.Sprintf("%s-%d", parent.Team.Key, child.Number)
		child.ParentID, child.Description = &parent.ID, description
		family = append(family, child)
		family[0].SubIssueIDs = append(family[0].SubIssueIDs, child.ID)
	}
	for batch := range slices.Chunk(family, 32) {
		if err := f.ImportIssues(t.Context(), ws, batch); err != nil {
			t.Fatal(err)
		}
	}
	return scaleIssuePersistenceView(t, f, bounded, false), ws, family
}

func TestIssueFamilyStatusPreimages(t *testing.T) {
	description := strings.Repeat("x", 320<<10)
	children := 999
	if raceDetector {
		// This checks memory, not concurrency. Writing and deleting 320 MB takes
		// a quarter of an hour under the race detector.
		children = 99
	}
	view, ws, family := issueStatusFamily(t, true, slices.Repeat([]string{description}, children))
	defer view.SetMetadataWorkLimitForTesting(256 << 20)()
	// Track just the SQL buffers. The callback still needs every decoded description.
	buffers := map[weak.Pointer[byte]]int{}
	ctx := context.WithValue(t.Context(), issueFamilyRowsObserverKey{}, func(rows map[string][]byte) {
		clear(buffers)
		for _, raw := range rows {
			buffers[weak.Make(&raw[0])] = cap(raw)
		}
	})
	scope := IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: new("p21-completed")}}
	got, err := view.UpdateIssueRecord(ctx, ws, family[0].ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
		runtime.GC()
		held := 0
		for p, size := range buffers {
			if p.Value() != nil {
				held += size
			}
		}
		if len(buffers) != children+1 || len(data.Issues) != children+1 || held >= 8<<20 {
			t.Fatalf("raw rows=%d decoded issues=%d retained bytes=%d", len(buffers), len(data.Issues), held)
		}
		for _, child := range data.Issues[1:] {
			if child.Description != description {
				t.Fatalf("description changed for %s", child.ID)
			}
		}
		return statePointEdit(data, target)
	})
	if err != nil || got.State.ID != "p21-completed" || got.Version != 2 || len(got.AffectedIssues) != 0 {
		t.Fatalf("state=%s version=%d affected=%d err=%v", got.State.ID, got.Version, len(got.AffectedIssues), err)
	}
}

func TestIssueFamilyStatusWriteDifferential(t *testing.T) {
	for _, changeLarge := range []bool{false, true} {
		t.Run(fmt.Sprintf("changeLarge=%t", changeLarge), func(t *testing.T) {
			type result struct {
				receipt domain.Issue
				rows    []domain.Issue
				history map[string][]issueFieldHistory
			}
			run := func(grouped bool) result {
				view, ws, family := issueStatusFamily(t, true, []string{"small", strings.Repeat("x", 80<<10)})
				input := domain.IssueUpdateInput{StateID: new("p21-completed")}
				if !grouped {
					input.Title = new(family[0].Title) // A second field selects single-row writes.
				}
				scope := IssueMutationScope{IncludeFamily: true, Payload: input}
				var large weak.Pointer[byte]
				ctx := context.WithValue(t.Context(), issueFamilyRowsObserverKey{}, func(rows map[string][]byte) {
					large = weak.Make(&rows[family[2].ID][0])
				})
				upserts := 0
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, issueRecordInsert) {
						upserts++
					}
				})
				updated, err := view.UpdateIssueRecord(ctx, ws, family[0].ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
					runtime.GC()
					if large.Value() != nil {
						t.Error("oversized preimage still held at callback")
					}
					if err := statePointEdit(data, target); err != nil {
						return err
					}
					target.CompletedAt, target.StatusChangedAt = &target.CreatedAt, &target.CreatedAt
					for i := range data.Issues {
						child := &data.Issues[i]
						if child != target && (changeLarge || child.ID == family[1].ID) {
							child.State = target.State
							child.Version++
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				want := 2
				if changeLarge {
					want = 3
				} else if grouped {
					want = 1
				}
				if upserts != want {
					t.Fatalf("grouped=%t upserts=%d want %d", grouped, upserts, want)
				}
				ids := []string{family[0].ID, family[1].ID, family[2].ID}
				tx := beginFenceTx(t, view)
				defer tx.Rollback()
				rows, err := view.loadIssueRecordsByID(t.Context(), tx, ws, ids, false)
				if err != nil {
					t.Fatal(err)
				}
				history, err := scopedContentChunked[issueFieldHistory](t.Context(), tx, ws, issueFieldHistoryKind, ids)
				if err != nil {
					t.Fatal(err)
				}
				updated.UpdatedAt = time.Time{}
				out := result{receipt: updated, history: history}
				for i, id := range ids {
					row := rows[id].issue
					changed := i < 2 || changeLarge
					version, state := family[i].Version, family[i].State.ID
					if changed {
						version++
						state = "p21-completed"
					}
					if row.Description != family[i].Description || row.State.ID != state || row.Version != version ||
						len(history[id]) != 1 || history[id][0].Fields["stateId"] != version {
						t.Fatalf("unexpected row or history for %s", id)
					}
					row.UpdatedAt, history[id][0].CreatedAt = time.Time{}, time.Time{}
					out.rows = append(out.rows, row)
				}
				return out
			}
			if single, grouped := run(false), run(true); !reflect.DeepEqual(single, grouped) {
				t.Fatal("receipt, stored issues or field histories differ from single-row writes")
			}
		})
	}
}

func TestIssueFamilyStatusReleasesOptionalRows(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("afterCallback=%t", late), func(t *testing.T) {
			descriptions := slices.Repeat([]string{strings.Repeat("x", 60<<10)}, 63)
			view, ws, family := issueStatusFamily(t, true, descriptions)
			initial := view.MetadataWorkUsedForTesting()
			var restore func()
			defer func() {
				if restore != nil {
					restore()
				}
			}()
			ctx := context.WithValue(t.Context(), issueFamilyRowsObserverKey{}, func(rows map[string][]byte) {
				if len(rows) != 64 || cap(rows[family[0].ID]) >= 8<<10 {
					t.Fatal("expected a small parent and 63 children")
				}
				for _, child := range family[1:] {
					raw := rows[child.ID]
					if len(raw) == 0 || len(raw) > 64<<10 {
						t.Fatalf("child bytes=%d", len(raw))
					}
					// Give each driver the same capacity for the locked row.
					rows[child.ID] = append(make([]byte, 0, 64<<10), raw...)
				}
				if !late {
					restore = view.SetMetadataWorkLimitForTesting(view.MetadataWorkUsedForTesting() + (4 << 20))
				}
			})
			calls, upserts := 0, 0
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, issueRecordInsert) {
					upserts++
				}
			})
			scope := IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: new("p21-completed")}}
			got, err := view.UpdateIssueRecord(ctx, ws, family[0].ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
				calls++
				if err := statePointEdit(data, target); err != nil {
					return err
				}
				if late {
					held := view.MetadataWorkUsedForTesting()
					if held < initial+63*(65536+128) {
						t.Fatal("family not retained")
					}
					restore = view.SetMetadataWorkLimitForTesting(held + 1024)
					for i := range data.Issues {
						if child := &data.Issues[i]; child.ID == family[1].ID {
							child.State = target.State
							child.Version++
						}
					}
				}
				return nil
			})
			want := 1
			if late {
				want++
			}
			if err != nil || calls != 1 || got.State.ID != "p21-completed" || got.Version != 2 || len(got.AffectedIssues) != want-1 || upserts != want || view.MetadataWorkUsedForTesting() != initial {
				t.Fatalf("calls=%d state=%s version=%d affected=%d upserts=%d work delta=%d err=%v", calls, got.State.ID, got.Version, len(got.AffectedIssues), upserts, view.MetadataWorkUsedForTesting()-initial, err)
			}
		})
	}
}
