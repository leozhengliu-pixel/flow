package main

import (
	"context"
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
	if prefix := namedUploadKey.FindString(key); prefix != "" {
		slog.WarnContext(ctx, "upload retained", "workspace", workspace, "object_key_prefix", prefix, "object_key_sha256", store.StoredUploadID(key))
	} else {
		slog.WarnContext(ctx, "upload retained", "workspace", workspace, "object_key", key)
	}
	return false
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
