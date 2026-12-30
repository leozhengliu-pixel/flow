package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueRowMentionInputs(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	tx := beginFenceTx(t, f.SQLiteStore)
	in := issueRowInputs{tx: tx, workspace: ws, rows: map[RecordKey]metadataCacheRow{}}
	in.store = f.SQLiteStore
	defer in.close()
	comment := discussionWriteInputs{boundedDiscussionAttempt: &boundedDiscussionAttempt{}, small: &smallRecordAttempt{store: f.SQLiteStore, tx: tx, workspace: ws}}
	id := "named-person"
	check := func(t *testing.T, name, text string, want bool) {
		t.Helper()
		user := domain.User{ID: id, Name: name, DisplayName: name, Email: "person@example.test"}
		journalScalePut(t, tx, ws, "users", id, user)
		if domain.UserMatchesTextMention(strings.ToLower(text), user) != want {
			t.Fatal("wrong mention fixture")
		}
		found := false
		err := comment.mentioned(t.Context(), text, func(key string) error {
			found = found || key == id
			return nil
		})
		if err != nil || found != want {
			t.Errorf("discussion match=%t want=%t err=%v", found, want, err)
		}
		statements, binds := 0, 0
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(_ string, args []any) {
			statements++
			binds += len(args)
		})
		keys, err := in.mentioned(ctx, text)
		found = false
		for _, key := range keys {
			found = found || key == (RecordKey{"users", id})
		}
		if err != nil || found != want || statements != 1 || binds != 2 {
			t.Errorf("issue match=%t want=%t statements=%d binds=%d err=%v", found, want, statements, binds, err)
		}
	}
	for _, name := range []string{"null", "Null", "NULL", "ΝΙΚΟΣ", "İrem", "张三", "Jo Ann", "İ rem"} {
		t.Run(name, func(t *testing.T) {
			check(t, name, "hi @"+strings.ReplaceAll(name, " ", ""), true)
			check(t, name, "@unrelated", false)
			if f.dialect == "mysql" {
				var folded string
				var omitted bool
				if err := tx.QueryRowContext(t.Context(), "SELECT LOWER(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.name'))),"+f.jsonText("data", "name")+" IS NULL FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?", ws, id).Scan(&folded, &omitted); err != nil {
					t.Fatal(err)
				}
				t.Logf("MySQL LOWER=%q Go=%q jsonText missing=%t", folded, strings.ToLower(name), omitted)
			}
		})
	}
	t.Run("imported key", func(t *testing.T) {
		id = "[imported]"
		check(t, "Alice", "@Alice", true)
		check(t, "İrem", "@irem", true)
	})
	t.Run("distinct initials", func(t *testing.T) {
		var text strings.Builder
		for i := range 22000 {
			text.WriteByte('@')
			text.WriteRune(rune(0x3400 + i))
		}
		check(t, "İrem", text.String()+"@irem", true)
	})
	t.Run("labels", func(t *testing.T) {
		for _, name := range []string{"null", "Null", "NULL"} {
			journalScalePut(t, tx, ws, "labels", name, domain.IssueLabel{ID: name, Name: name})
		}
		if err := in.loadLabelsNamed(t.Context(), []string{"NULL"}); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"null", "Null", "NULL"} {
			if _, ok := in.rows[RecordKey{"labels", name}]; !ok {
				t.Errorf("missing label %q", name)
			}
		}
	})
}

// Count the SQL result itself, before Go filters candidate handles.
func TestIssueRowMentionDirectoryBytes(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	tx := beginFenceTx(t, f.SQLiteStore)
	in := issueRowInputs{tx: tx, workspace: ws}
	in.store = f.SQLiteStore
	if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='users'", ws); err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < 5000; offset += 100 {
		var args []any
		for i := offset; i < offset+100; i++ {
			id := fmt.Sprintf("user%04d", i)
			name := "张" + string(rune(0x4e00+i))
			raw, err := json.Marshal(domain.User{ID: id, Name: name, DisplayName: name, Email: id + "@example.test"})
			if err != nil {
				t.Fatal(err)
			}
			args = append(args, ws, id, i, raw)
		}
		values := strings.TrimSuffix(strings.Repeat("(?, 'users', ?, ?, ?),", 100), ",")
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES "+values, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{"@unrelated", "@张一"} {
		var query string
		var binds []any
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			query, binds = q, append([]any(nil), args...)
		})
		keys, err := in.mentioned(ctx, text)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := tx.QueryContext(t.Context(), query, binds...)
		if err != nil {
			t.Fatal(err)
		}
		count, size := 0, 0
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			count++
			size += len(id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := 0
		if text == "@张一" {
			want = 1
		}
		t.Logf("%s: %d rows %d bytes", text, count, size)
		if len(keys) != want || count != want || size != want*8 || want == 1 && keys[0].ID != "user0000" {
			t.Errorf("%s: got %d keys, %d rows and %d bytes", text, len(keys), count, size)
		}
	}
}
