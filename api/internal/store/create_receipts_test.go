package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestCreateReceiptClaimExpiry(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "receipts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	ctx, now := t.Context(), time.Now()
	claim, _, err := repo.ClaimCreateReceipt(ctx, "test-workspace", "key", now)
	if err != nil || claim == 0 {
		t.Fatalf("could not reserve create: %v", err)
	}
	if other, result, err := repo.ClaimCreateReceipt(ctx, "test-workspace", "key", now); err != nil || other != 0 || len(result) != 0 {
		t.Fatalf("pending receipt could be claimed again: %v", err)
	}
	if err := repo.FinishCreateReceipt(ctx, "key", claim, []byte("first receipt")); err != nil {
		t.Fatal(err)
	}
	if other, result, err := repo.ClaimCreateReceipt(ctx, "test-workspace", "key", now); err != nil || other != 0 || string(result) != "first receipt" {
		t.Fatalf("failed to replay receipt: %s %v", result, err)
	}
	newClaim, _, err := repo.ClaimCreateReceipt(ctx, "test-workspace", "key", now.Add(CreateReceiptTTL))
	if err != nil || newClaim <= claim {
		t.Fatalf("expired receipt still in use: %v", err)
	}
	if err := repo.FinishCreateReceipt(ctx, "key", claim, []byte("stale receipt")); err != nil {
		t.Fatal(err)
	}
	if other, result, err := repo.ClaimCreateReceipt(ctx, "test-workspace", "key", now.Add(CreateReceiptTTL)); err != nil || other != 0 || len(result) != 0 {
		t.Fatalf("expired claim replaced active claim: %v", err)
	}
	run := AgentRun{ID: "run", WorkspaceKey: "test-workspace"}
	if err := repo.SaveAgentRunKey(ctx, run, "key", []byte("run state")); err != nil {
		t.Fatal(err)
	}
	if count, err := repo.PruneCreateReceipts(ctx, now.Add(2*CreateReceiptTTL)); err != nil || count != 1 {
		t.Fatalf("pruned %d receipts, want one: %v", count, err)
	}
	if result, _, err := repo.AgentRunKey(ctx, run.ID, "key"); err != nil || string(result) != "run state" {
		t.Fatalf("pruning affected run state: %v", err)
	}
}
