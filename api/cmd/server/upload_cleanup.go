package main

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"time"

	"flow/api/internal/objectstore"
	"flow/api/internal/store"
)

// Some attachment keys end in a user-supplied filename. Keep the generated
// prefix searchable and identify the exact key by its digest in that case.
var namedUploadKey = regexp.MustCompile(`^(agent_attachment_[0-9]+_[0-9a-z]+_[0-9]+|[a-z_]+_[0-9]+_[0-9a-z]+)_`)

func uploadCleanupAllowed(ctx context.Context, workspace, key string, err error) bool {
	if err == nil {
		return false
	}
	if !store.MayHaveCommitted(err) {
		return true
	}
	logRetainedUpload(ctx, workspace, key)
	return false
}

func logRetainedUpload(ctx context.Context, workspace, key string) {
	if prefix := namedUploadKey.FindString(key); prefix != "" {
		slog.WarnContext(ctx, "upload retained", "workspace", workspace, "object_key_prefix", prefix, "object_key_sha256", store.StoredUploadID(key))
	} else {
		slog.WarnContext(ctx, "upload retained", "workspace", workspace, "object_key", key)
	}
}

func deleteStoredFile(ctx context.Context, storage objectstore.Store, key string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return storage.Delete(cleanup, key)
}

func discardFailedUpload(ctx context.Context, storage objectstore.Store, workspace, key string, err error) {
	if uploadCleanupAllowed(ctx, workspace, key, err) {
		_ = deleteStoredFile(ctx, storage, key)
	}
}

// Overlapping requests with the same client ID share an object key. Check
// for its owner even when Put failed before we attempted the insert.
func (s *server) discardFailedArtifact(ctx context.Context, storage objectstore.Store, workspace, key string, writeErr error) {
	if writeErr != nil && !uploadCleanupAllowed(ctx, workspace, key, writeErr) {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _, _, err := s.store.CodingArtifactByObject(cleanup, key)
	if !errors.Is(err, store.ErrCodingArtifactNotFound) {
		logRetainedUpload(ctx, workspace, key)
		return
	}
	_ = storage.Delete(cleanup, key)
}
