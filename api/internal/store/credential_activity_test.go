package store

import (
	"context"
	"testing"
	"time"
)

func TestDrainCredentialActivityWaitsForWrites(t *testing.T) {
	repo, data, key := apiKeyRecordFixture(t)
	ctx := t.Context()
	_, token, err := repo.Login(ctx, data.Viewer.Email, "test-password")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	scaleSetSeen(t, repo, token, formatStoredTime(before.Add(-time.Hour)))
	if _, err := repo.AuthenticatePollingSession(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordAPIKeyUse(ctx, data.Workspace.URLKey, key.ID, ""); err != nil {
		t.Fatal(err)
	}

	drain, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := repo.DrainCredentialActivity(drain); err != nil {
		t.Fatal(err)
	}
	credential, err := repo.AuthenticateAPIKeyRecord(ctx, data.Workspace.URLKey, key.SecretHash, nil)
	if err != nil {
		t.Fatal(err)
	}
	if credential.Key.LastUsedAt == nil || credential.Key.LastUsedAt.Before(before) {
		t.Fatal("API key use did not commit before the drain returned")
	}
	if seen, err := time.Parse(time.RFC3339Nano, scaleSeen(t, repo, token)); err != nil || seen.Before(before) {
		t.Fatalf("session touch did not commit before the drain returned: %v", err)
	}
}
