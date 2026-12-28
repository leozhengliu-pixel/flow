package store

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestRowAuthorizationStatements(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	view := scaleIssueAuthorizationView(t, f, false)
	for _, test := range []struct {
		name                       string
		count, keyBytes, bodyBytes int
		pages                      []int
	}{
		{"short", 5, 12, 128, []int{5}},
		{"headers", 800, 12, 128, []int{100, 100, 50, 100, 100, 50, 100, 100, 50, 50}},
		{"keys", 100, 180, 256, []int{91, 9}},
		{"bytes", 5, 12, 128 << 10, []int{2, 2, 1}},
		{"single row admission", 2, 12, 128 << 10, []int{1, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			issues := make([]domain.Issue, test.count)
			for start := 0; start < len(issues); start += 100 {
				var args []any
				for i := start; i < min(start+100, len(issues)); i++ {
					key := fmt.Sprintf("team-%0*d", test.keyBytes-5, i)
					issues[i].Team.ID = key
					// The projected map follows the JSON ID, even when the
					// physical keys of two references are exchanged.
					own := fmt.Sprintf("team-%0*d", test.keyBytes-5, test.count-1-i)
					raw := fmt.Sprintf(`{"id":"%s","key":"K%d","private":true}`, own, i)
					args = append(args, ws, key, i, []byte(raw+strings.Repeat(" ", test.bodyBytes-len(raw))))
				}
				values := strings.TrimSuffix(strings.Repeat("(?,'teams',?,?,?),", len(args)/4), ",")
				if _, err := tx.ExecContext(t.Context(), "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES "+values, args...); err != nil {
					t.Fatal(err)
				}
			}
			r := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: view}, query: IssueRecordQuery{Workspace: ws}}
			defer r.Close()
			if test.name == "single row admission" {
				release, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting() - (650 << 10))
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			var counts, lengths int
			var pages []int
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				switch {
				case strings.HasPrefix(q, "SELECT COUNT(*)"):
					counts++
				case strings.HasPrefix(q, "SELECT field,record_key,"):
					lengths++
				case strings.Contains(q, " THEN data ELSE NULL END"):
					width := strings.Count(q, " THEN data ELSE NULL END")
					if len(args) != 4*width {
						t.Fatalf("unexpected body arguments: %d", len(args))
					}
					pages = append(pages, width)
				default:
					t.Fatalf("unexpected reference query: %.80s", q)
				}
			})
			if err := r.refreshReferences(ctx, tx, issues); err != nil {
				t.Fatal(err)
			}
			want := (test.count + 249) / 250
			if counts != want || lengths != want || !slices.Equal(pages, test.pages) {
				t.Fatalf("counts=%d lengths=%d body statements=%d first widths=%v, want %d header pairs and %v", counts, lengths, len(pages), pages[:min(len(pages), 10)], want, test.pages)
			}
			for i, issue := range issues {
				if issue.Team.Key != fmt.Sprintf("K%d", test.count-1-i) || !issue.Team.Private {
					t.Fatalf("missing team projection at %d", i)
				}
			}
		})
	}
	// Change the rows in this same transaction after length selection.
	// A point read and a grouped read must report the same failure.
	for _, test := range []struct {
		name, query string
		want        error
	}{
		{"deleted", "DELETE FROM workspace_metadata_records", sql.ErrNoRows},
		{"longer", "UPDATE workspace_metadata_records SET data=?", io.ErrUnexpectedEOF},
		{"shorter", "UPDATE workspace_metadata_records SET data=?", io.ErrUnexpectedEOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, n := range []int{1, 3} {
				t.Run(fmt.Sprint(n), func(t *testing.T) {
					tx, err := f.db.BeginTx(t.Context(), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					issues := make([]domain.Issue, n)
					for i := range issues {
						id := fmt.Sprintf("ref-change-%d", i)
						issues[i].Creator.ID = id
						journalScalePut(t, tx, ws, "users", id, map[string]string{"id": id})
					}
					r := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: view}, query: IssueRecordQuery{Workspace: ws}}
					defer r.Close()
					hit := false
					ctx := WithSQLStatementObserver(t.Context(), func(q string) {
						if hit || !strings.Contains(q, " THEN data ELSE NULL END") {
							return
						}
						hit = true
						args := []any{ws, issues[n-1].Creator.ID}
						if test.name != "deleted" {
							raw := `{}`
							if test.name == "longer" {
								raw = `{"id":"a much longer replacement"}`
							}
							args = append([]any{[]byte(raw)}, args...)
						}
						if _, err := tx.ExecContext(t.Context(), test.query+" WHERE workspace_key=? AND field='users' AND record_key=?", args...); err != nil {
							t.Fatal(err)
						}
					})
					if err := r.refreshReferences(ctx, tx, issues); !hit || !errors.Is(err, test.want) {
						t.Fatalf("n=%d hit=%t err=%v want %v", n, hit, err, test.want)
					}
				})
			}
		})
	}
}
