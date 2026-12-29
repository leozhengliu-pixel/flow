package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
)

func checkReferenceRoom(t *testing.T, r *IssueWriteAuthorizationRead, roomKiB int) (context.Context, func()) {
	t.Helper()
	view := r.owner.store
	release := func() {}
	if roomKiB > 0 {
		var err error
		release, err = view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting() - (roomKiB << 10))
		if err != nil {
			t.Fatal(err)
		}
	}
	room := view.MetadataWorkReadRoomForTesting()
	ctx, demand := withMetadataWorkDemand(t.Context())
	return ctx, func() {
		defer release()
		r.Close()
		if got := view.MetadataWorkReadRoomForTesting(); got != room || demand.active != 0 || demand.need != 0 {
			t.Errorf("after Close room=%d want %d, active=%d refused=%d", got, room, demand.active, demand.need)
		}
	}
}

func TestRowAuthorizationStatements(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws := f.data.Workspace.URLKey
	view := scaleIssueAuthorizationView(t, f, false)
	for _, test := range []struct {
		name                                string
		count, keyBytes, bodyBytes, roomKiB int
		pages                               []int
	}{
		{"short", 5, 12, 128, 0, []int{5}},
		{"headers", 800, 12, 128, 0, []int{100, 100, 50, 100, 100, 50, 100, 100, 50, 50}},
		{"keys", 100, 180, 256, 0, []int{91, 9}},
		{"bytes", 5, 12, 128 << 10, 0, []int{2, 2, 1}},
		{"single row admission", 2, 12, 128 << 10, 650, []int{1, 1}},
		{"validation room", 2, 12, 128 << 10, 900, []int{2, 1, 1}},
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
			ctx, closeRead := checkReferenceRoom(t, r, test.roomKiB)
			defer closeRead()
			var counts, lengths int
			var pages []int
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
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
	// Give the real header query a deterministic order just for this fixture.
	t.Run("ordered headers", func(t *testing.T) {
		_, dsn, _, err := databaseConnection(config, f.dialect)
		if err != nil {
			t.Fatal(err)
		}
		pool := sql.OpenDB(orderedReferenceConnector{sqlConnector{f.db.Driver(), dsn, new(atomic.Int64)}})
		defer pool.Close()
		db := &sqlDatabase{DB: pool, dialect: f.dialect}
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
				run := func(room int) int {
					tx, err := db.BeginTx(t.Context(), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					// The second team fits validation but its key needs more
					// room during projection, after the ID has been retained.
					bodies := []string{
						`{"id":"ref-0","key":"first"}`,
						`{"id":"ref-0","key":"` + strings.Repeat("x", 4096) + `"}`,
						`{"id":"ref-2"}`,
						`{"id":"ref-0","key":"third"}`,
						`{"id":"ref-0","key":"last"}`,
					}
					if fail {
						bodies[3], bodies[4] = `{"id":false}`, `[]`
					}
					issues := make([]domain.Issue, len(bodies))
					for i, raw := range bodies {
						id := fmt.Sprintf("ref-%d", i)
						field := "teams"
						issues[i].Team.ID = id
						if i == 2 {
							field = "users"
							issues[i].Creator.ID = id
						}
						if i < 2 {
							raw += strings.Repeat(" ", (128<<10)-len(raw))
						}
						if _, err := tx.ExecContext(t.Context(), "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)", ws, field, id, i, []byte(raw)); err != nil {
							t.Fatal(err)
						}
					}
					r := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: view}, query: IssueRecordQuery{Workspace: ws}}
					ctx, closeRead := checkReferenceRoom(t, r, room)
					defer closeRead()
					var pages []string
					ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
						if width := strings.Count(q, " THEN data ELSE NULL END"); width > 0 {
							pages = append(pages, fmt.Sprintf("%s/%s/%d", args[2], args[3], width))
						}
					})
					err = r.refreshReferences(ctx, tx, issues)
					if fail {
						if !errors.Is(err, ErrMetadataJSONString) {
							t.Fatalf("want first invalid ID before invalid object, got %v", err)
						}
					} else if err != nil || issues[0].Team.Key != "last" {
						t.Fatalf("last team key=%q err=%v", issues[0].Team.Key, err)
					}
					want := []string{"teams/ref-0/1", "teams/ref-1/1", "users/ref-2/1", "teams/ref-3/2"}
					if room == 960 {
						want[0] = "teams/ref-0/2"
					}
					if !slices.Equal(pages, want) {
						t.Errorf("room=%d body reads %v want %v", room, pages, want)
					}
					return (room << 10) - view.MetadataWorkReadRoomForTesting()
				}
				points, resumed := run(650), run(960)
				if resumed != points {
					t.Errorf("retained %d bytes, point reads retained %d", resumed, points)
				}
			})
		}
	})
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

type orderedReferenceConnector struct{ sqlConnector }
type orderedReferenceConn struct{ sqlConn }

func (c orderedReferenceConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.sqlConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return orderedReferenceConn{conn.(sqlConn)}, nil
}

func (c orderedReferenceConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.HasPrefix(q, "SELECT field,record_key,") {
		q += " ORDER BY collection_order"
	}
	return c.sqlConn.QueryContext(ctx, q, args)
}
