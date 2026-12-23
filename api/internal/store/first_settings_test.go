package store

import (
	"encoding/json"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestTeamSettingsFirstWritePeers(t *testing.T) {
	for name, pair := range peerStoreSets(t) {
		t.Run(name, func(t *testing.T) {
			first, second, workspace, _ := racePair(t, pair)
			id := "team_" + raceStamp()
			metadataEdit(t, first, workspace, "test.team", id, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: "FST", Name: "First"})
				return nil
			})
			reloadPeers(t, first, second)
			base := storedState(t, first, workspace).TeamSettings[id]
			if base.TeamID != id {
				t.Fatal("missing default team settings")
			}
			// Both transactions start with the same derived settings. SQLite
			// uses a single writer, so run its two stale edits in sequence.
			write := func(repo *SQLiteStore, settings domain.TeamSettings) error {
				tx, err := repo.db.BeginTx(t.Context(), repo.recordTxOptions())
				if err != nil {
					return err
				}
				defer tx.Rollback()
				before, err := json.Marshal(base)
				if err != nil {
					return err
				}
				after, err := json.Marshal(settings)
				if err != nil {
					return err
				}
				changes := []metadataRecordChange{{field: "teamSettings", key: id, base: before, raw: after}}
				if err := writeMetadataRecordChanges(t.Context(), tx, workspace, issueReferences{}, changes); err != nil {
					return err
				}
				return tx.Commit()
			}
			a, b := base, base
			a.Description, b.IssueSharingEnabled = "First", true
			done := make(chan error, 1)
			var errA, errB error
			if name == "sqlite" {
				errA = write(first, a)
				errB = write(second, b)
			} else {
				go func() { done <- write(first, a) }()
				errB = write(second, b)
				errA = <-done
			}
			if errA != nil && errB != nil {
				t.Fatalf("both first writes failed: %v, %v", errA, errB)
			}
			for _, err := range []error{errA, errB} {
				if err != nil && !errors.Is(err, ErrConcurrentWrite) {
					t.Fatal(err)
				}
			}
			var got domain.TeamSettings
			if err := json.Unmarshal(storedRecord(t, first, workspace, "teamSettings", id), &got); err != nil {
				t.Fatal(err)
			}
			if errA == nil && got.Description != a.Description || errB == nil && !got.IssueSharingEnabled {
				t.Fatalf("committed settings lost: description %q, sharing %v", got.Description, got.IssueSharingEnabled)
			}
		})
	}
}

func TestDeletedTeamSettingsStayDeleted(t *testing.T) {
	for name, pair := range peerStoreSets(t) {
		t.Run(name, func(t *testing.T) {
			first, second, workspace, _ := racePair(t, pair)
			id := "team_" + raceStamp()
			metadataEdit(t, first, workspace, "team.created", id, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: "DEL", Name: "Deleted"})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Description: "Original"}
				return nil
			})
			storedRecord(t, first, workspace, "teamSettings", id)
			reloadPeers(t, second)
			second.SetWorkspaceCoordinator(nil)
			deleteScopedTeam(t, first, workspace, id)
			metadataEdit(t, second, workspace, "team.settings_updated", id, func(data *domain.Bootstrap) error {
				settings, ok := data.TeamSettings[id]
				if !ok {
					return errors.New("expected a stale copy of the deleted settings")
				}
				settings.Description = "Changed"
				data.TeamSettings[id] = settings
				return nil
			})
			var count int
			if err := first.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','teamSettings') AND record_key=?", workspace, id).Scan(&count); err != nil || count != 0 {
				t.Fatalf("rows after team deletion = %d, %v", count, err)
			}
		})
	}
}
