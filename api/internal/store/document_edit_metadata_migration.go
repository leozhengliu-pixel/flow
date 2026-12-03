package store

import (
	"context"
	"fmt"
	"slices"

	"flow/api/internal/domain"
)

const documentEditMetadataMigrationVersion = 1042

// Migrate known authors without changing existing access. The omitted
// Restricted field preserves legacy inheritance until an owner changes it.
func (s *SQLiteStore) migrateDocumentEditMetadata(ctx context.Context) error {
	for _, workspace := range s.WorkspaceKeys() {
		err := s.rerunBackgroundWrite(ctx, "document edit metadata migration", workspace, func() error {
			data, ok := s.storedWorkspace(workspace)
			if !ok {
				return nil
			}
			var candidates []int
			for index, document := range data.Documents {
				if knownDocumentEditor(document).ID != "" {
					candidates = append(candidates, index)
				}
			}
			for batch := range slices.Chunk(candidates, documentAccessMigrationBatch) {
				if err := s.migrateDocumentEditorBatch(ctx, workspace, batch); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("workspace %q: %w", workspace, err)
		}
	}
	return nil
}

func knownDocumentEditor(document domain.Document) domain.User {
	if document.UpdatedBy != nil || document.UpdatedAt.IsZero() {
		return domain.User{}
	}
	for _, revision := range document.Revisions {
		if revision.CreatedAt.Equal(document.UpdatedAt) {
			return revision.Author
		}
	}
	if document.Version <= 1 && document.UpdatedAt.Equal(document.CreatedAt) {
		return document.Creator
	}
	return domain.User{}
}

func (s *SQLiteStore) migrateDocumentEditorBatch(ctx context.Context, workspace string, batch []int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	before, ok := s.storedWorkspace(workspace)
	if !ok {
		return nil
	}
	after := before
	after.Documents = slices.Clone(before.Documents)
	for _, index := range batch {
		if index < len(after.Documents) {
			doc := &after.Documents[index]
			if editor := knownDocumentEditor(*doc); editor.ID != "" {
				doc.MarkUpdated(editor, doc.UpdatedAt)
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.persistMetadataTx(ctx, tx, workspace, before, &after); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.installWorkspace(workspace, after, false)
	s.dropMetadataCache(ctx, workspace)
	s.mu.Lock()
	if !slices.Contains(s.startupCacheDrops, workspace) {
		s.startupCacheDrops = append(s.startupCacheDrops, workspace)
	}
	s.mu.Unlock()
	return nil
}
