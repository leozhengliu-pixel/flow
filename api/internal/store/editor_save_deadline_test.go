package store

import (
	"errors"
	"testing"
	"time"
)

func TestEditorSaveDeadlineAtCommit(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	for _, source := range []string{"session", "admission"} {
		t.Run(source, func(t *testing.T) {
			tx := beginFenceTx(t, f.SQLiteStore)
			ctx := t.Context()
			stamp, err := readMetadataStamp(ctx, tx, ws)
			if err != nil {
				t.Fatal(err)
			}
			edit := &residentDocumentEdit{
				store: view, workspace: ws, deadline: time.Now().Add(time.Hour),
				profile: &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{EditorSave: true, CopyFollowed: true}},
			}
			deadline := &edit.deadline
			if source == "admission" {
				authority := &WriteAuthority{deadline: edit.deadline}
				ctx = WithWriteAuthority(ctx, authority)
				deadline = &authority.deadline
			}
			checked := false
			old := f.db.commitHooks.Swap(&commitHooks{afterMetadataStamps: func(current *sqlTx) {
				if current == tx {
					// Model the clock crossing the deadline during the final stamp read.
					*deadline = time.Unix(1, 0)
					checked = true
				}
			}})
			defer f.db.commitHooks.Store(old)
			out := &residentWriteOutcome{}
			err = edit.commitEditorSave(ctx, tx, stamp, out)
			if !checked || !errors.Is(err, ErrAuthExpired) || tx.commitStarted || out.written {
				t.Fatalf("stamp checked=%t err=%v commit started=%t written=%t", checked, err, tx.commitStarted, out.written)
			}
		})
	}
}
