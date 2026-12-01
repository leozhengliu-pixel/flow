package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

func TestScaleDocumentCheckpointMixedVersionRollout(t *testing.T) {
	current, previous := os.Getenv("DOCUMENT_UNPACK_CURRENT_BINARY"), os.Getenv("DOCUMENT_UNPACK_PREVIOUS_BINARY")
	if current == "" || previous == "" {
		t.Skip("set DOCUMENT_UNPACK binary paths to test live mixed-version writers")
	}
	config := metadataPrepareDatabase(t)
	dir := t.TempDir()
	setDocumentBinaryTestEnvironment(t, config, dir)
	legacyConfig, currentConfig := filepath.Join(dir, "legacy.yaml"), filepath.Join(dir, "current.yaml")
	setting := ""
	if config.Driver == "sqlite" {
		setting = "true"
	}
	for path, value := range map[string]string{legacyConfig: "", currentConfig: setting} {
		if err := os.WriteFile(path, []byte(documentBinaryTestYAML(value)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old, stopOld, _ := startDocumentUnpackAPI(t, previous, dir, legacyConfig)
	client, _ := verifiedAuthClient(t, old, "Rollout owner", idgen.New("rollout-")+"@example.test")
	createWorkspace := func() string {
		t.Helper()
		created := documentUnpackRequest[domain.Bootstrap](t, client, http.MethodPost, old+"/api/workspaces", "", map[string]any{
			"name": "Mixed-version test", "urlKey": idgen.New("rollout-"), "region": "us", "tutorial": false,
		}, http.StatusCreated)
		return created.Workspace.URLKey
	}
	workspace, legacyWorkspace := createWorkspace(), createWorkspace()
	path, patch, original := createDocumentUnpackFixture(t, client, old, workspace, 1_200_000)
	upgraded, _, _ := startDocumentUnpackAPI(t, current, dir, currentConfig)
	if read := documentUnpackRequest[documentUnpackBody](t, client, http.MethodGet, upgraded+path+"?history=summary", workspace, nil, http.StatusOK); read.digest() != original.digest() {
		t.Fatal("the upgraded replica could not read the old replica's document")
	}
	refuse := func() {
		t.Helper()
		documentUnpackRequest[any](t, client, http.MethodPatch, upgraded+path+"/checkpoint", workspace, patch, http.StatusUnprocessableEntity)
	}
	refuse()
	createDocumentUnpackFixture(t, client, upgraded, workspace, 1_200_000)
	// Use a separate workspace so legacy catalog writes do not interfere with
	// the upgraded replica's checkpoint fixture.
	documentUnpackRequest[domain.Document](t, client, http.MethodPost, old+"/api/documents", legacyWorkspace, map[string]any{
		"title": "Written by the old replica", "content": "Saved during rollout",
	}, http.StatusCreated)
	check := exec.CommandContext(t.Context(), current, "documents", "check", "--config", currentConfig)
	check.Dir = dir
	output, err := check.Output()
	var report store.DocumentUnpackReport
	if err != nil || json.Unmarshal(output, &report) != nil || report != (store.DocumentUnpackReport{}) {
		t.Fatalf("mixed-version database contains checkpoint data: %s (%v)", output, err)
	}
	stopOld()
	refuse()

	confirm := exec.CommandContext(t.Context(), current, "documents", "confirm-rollout", "--config", currentConfig)
	confirm.Dir = dir
	if output, err := confirm.CombinedOutput(); err != nil {
		t.Fatalf("confirm rollout: %v: %.1000s", err, output)
	}
	receipt := documentUnpackRequest[publicapi.DocumentSnapshotReceipt](t, client, http.MethodPatch, upgraded+path+"/checkpoint", workspace, patch,
		http.StatusAccepted, http.StatusUnprocessableEntity)
	if receipt.Receipt == "" {
		t.Fatal("the running upgraded replica did not acknowledge a checkpoint after confirmation")
	}
	folded := documentUnpackRequest[documentUnpackBody](t, client, http.MethodGet, upgraded+path, workspace, nil, http.StatusOK)
	splice := patch.SnapshotDelta.Content
	if folded.Content != original.Content[:splice.Offset]+splice.Insert+original.Content[splice.Offset:] {
		t.Fatal("the acknowledged edit did not fold into the document")
	}
}
