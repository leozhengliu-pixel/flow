package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestTemplateCreateActivityStatements(t *testing.T) {
	checkGroupActivityWrites(t, "template")
}

func TestFamilyCloseActivityStatements(t *testing.T) {
	checkGroupActivityWrites(t, "family")
}

func checkGroupActivityWrites(t *testing.T, action string) {
	t.Helper()
	for _, n := range []int{1, 10, 100} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := issueGroupFixture(t, action, n, n)
			key := f.data.Workspace.URLKey
			snapshot := func() []any {
				reader := scaleTriageWriterFixture{reader: &scaleDatabase{config: f.config, reader: f.db.DB}}
				return []any{f.syncState(t), issueGoldenHead(t, f.repository, key),
					reader.rows(t, "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?", key),
					reader.rows(t, "SELECT kind,resource_id,id,record_version,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id", key),
					reader.rows(t, "SELECT issue_id,user_id,last_at FROM issue_actor_records WHERE workspace_key=? ORDER BY issue_id,user_id", key),
					reader.rows(t, "SELECT activity_id,cycle_id,issue_id FROM issue_activity_cycles WHERE workspace_key=? ORDER BY activity_id,cycle_id", key),
				}
			}
			if n == 10 {
				before := snapshot()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reached := false
				ctx = store.WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, "DELETE FROM issue_activity_cycles ") {
						reached = true
						cancel()
					}
				})
				r, _ := issueGroupRequest(t, f, action, n, 0)
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
				if !reached || w.Code < 400 || !reflect.DeepEqual(before, snapshot()) {
					t.Fatalf("activity rollback reached=%t HTTP=%d", reached, w.Code)
				}
			}
			type calls struct{ Heads, Probes, Writes, Actors, Cleanup int }
			var got calls
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				switch {
				case strings.Contains(q, " FROM workspace_content_records ") && strings.Contains(q, " ORDER BY created_at DESC,id DESC LIMIT 1") && (strings.Contains(q, "kind='activity'") || strings.Contains(q, "kind='comment'")):
					got.Heads++
				case strings.HasPrefix(q, "INSERT INTO issue_actor_records("):
					got.Actors++
				case strings.HasPrefix(q, "DELETE FROM issue_activity_cycles "):
					got.Cleanup++
				case issueGroupSQL(q, args) == "activities":
					if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") {
						got.Probes++
					} else if strings.HasPrefix(q, "INSERT INTO ") {
						got.Writes++
					}
				}
			})
			r, ids := issueGroupRequest(t, f, action, n, 0)
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			checkIssueGroup(t, f, action, n, ids, w)
			pages := 1
			if f.db.driver == "sqlite" && n > 90 {
				pages = 2
			}
			want := calls{Probes: n, Writes: pages, Actors: pages, Cleanup: pages}
			if action == "family" {
				want.Heads = 2 * n
			}
			if got != want {
				t.Fatalf("activity statements %+v, want %+v", got, want)
			}
		})
	}
}
