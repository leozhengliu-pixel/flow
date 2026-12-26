package store

import (
	"database/sql"
	"errors"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestUserSettingsWithLostCommitAnswer(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	actor := f.data.Viewer
	var lost *lostCommitAnswer
	view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if lost == nil && tx.metadataCommitStamps[ws] != nil {
			lost = &lostCommitAnswer{tx.context(), tx}
			tx.ctx = lost
		}
	}})
	defer view.db.commitHooks.Store(nil)
	err := view.MutateUserSettings(ContextWithActor(t.Context(), actor), ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
		v := data.UserSettings[actor.ID]
		v.UserID, v.Language = actor.ID, "fr"
		data.UserSettings[actor.ID] = v
		return nil
	})
	view.db.commitHooks.Store(nil)
	if lost == nil || lost.tx != nil || !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("commit answer: %v", err)
	}
	assertUnpublishedThenRefreshed(t, f, view, ws)
}

// A checked commit may publish one workspace and advance another. Both
// copies need a refresh when the outcome is unknown.
func TestMetadataCommitMarksEachWorkspace(t *testing.T) {
	f := journalScaleDatabase(t)
	other := selectedExtraWorkspace(t, f, idgen.New("other-"))
	ws, second := f.data.Workspace.URLKey, other.Workspace.URLKey
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.captureMetadataCommitStamp(ws)
	tx.queueCacheRevision(second, cacheKindMetadata)
	tx.ctx = &lostCommitAnswer{tx.context(), tx}
	if err := tx.commitChecked(nil, nil); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("commit answer: %v", err)
	}
	for _, key := range []string{ws, second} {
		if !f.WorkspaceUnpublished(key) {
			t.Errorf("unmarked workspace %s", key)
		}
	}
}
