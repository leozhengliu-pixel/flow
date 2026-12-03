package main

import (
	"context"
	"errors"
	"os"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// trashedUploads lists the uploaded files that the trash entries matching
// keep attach (issue, document, customer request and update attachments).
// Deleted items keep their files while they can be restored; purging the
// entry releases them (releaseTrashedUploads).
func trashedUploads(entries []domain.TrashEntry, keep func(domain.TrashEntry) bool) []string {
	names := []string{}
	for _, entry := range entries {
		if keep(entry) {
			names = append(names, store.AttachmentUploads(entry.Payload)...)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// releaseTrashedUploads deletes the files of purged trash entries that
// nothing else uses: no issue of the workspace attaches them, no remaining
// trash entry does, and no other workspace owns or attaches them.
func (s *server) releaseTrashedUploads(ctx context.Context, workspace string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	if s.store.BoundedMetadataEnabled() {
		read, err := s.store.BeginRetainedUploadRead(ctx, workspace, names)
		if err != nil {
			return err
		}
		defer read.Close()
		names = read.Names
	} else if data, ok := s.store.WorkspaceMetadataFields(workspace, "trash"); ok {
		remaining := trashedUploads(data.Trash, func(domain.TrashEntry) bool { return true })
		names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
			_, found := slices.BinarySearch(remaining, name)
			return found
		})
	}
	releasable, err := s.store.ReleasableUploads(ctx, workspace, names)
	if err != nil || len(releasable) == 0 {
		return err
	}
	storage, err := s.storage()
	if err != nil {
		return err
	}
	deleted := make([]string, 0, len(releasable))
	var deleteErr error
	for _, name := range releasable {
		if err := storage.Delete(ctx, name); err != nil && !errors.Is(err, os.ErrNotExist) {
			if deleteErr == nil {
				deleteErr = err
			}
			continue
		}
		deleted = append(deleted, name)
	}
	return errors.Join(deleteErr, s.store.DeleteWorkspaceFileUploads(ctx, workspace, deleted))
}
