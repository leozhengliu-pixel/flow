package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJournalProjectProofBounds(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	key := RecordKey{"projects", summaryProjectID}
	version, deleted, err := f.RecordVersion(t.Context(), ws, key)
	if err != nil || deleted || version == "" {
		t.Fatalf("invalid version %q deleted=%v err=%v", version, deleted, err)
	}
	read := func(want string, present bool) {
		t.Helper()
		chunks, reads := 0, 0
		ctx := WithSQLStatementObserver(t.Context(), func(query string) {
			q := strings.ToUpper(query)
			if strings.Contains(q, "WORKSPACE_METADATA_RECORDS") {
				reads++
				if strings.Contains(q, "SUBSTR") {
					chunks++
				}
			}
		})
		raw, err := f.JournalProjectProof(ctx, ws, RecordDelta{Key: key, Version: want})
		if err != nil || (raw != nil) != present || chunks != 0 || reads != 1 {
			t.Fatalf("proof bytes=%d reads=%d chunks=%d err=%v", len(raw), reads, chunks, err)
		}
		if present {
			var body struct{ ID string }
			if err := json.Unmarshal(raw, &body); err != nil || body.ID != key.ID {
				t.Fatalf("unexpected project %q err=%v", body.ID, err)
			}
		}
	}
	read(version, true)
	read(version+"0", false)
	project := documentPointStoredProject(t, f, key.ID)
	project.Description = strings.Repeat("x", MetadataRecordPageMaxBytes)
	raw, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", raw, ws, key.ID); err != nil {
		t.Fatal(err)
	}
	read(version, false)
}
