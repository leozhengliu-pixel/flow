package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitRecoveryUsesParent(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, w := t.Context(), f.data.Workspace
	enableProjectSplitWrites(t, f)
	p := domain.Project{ID: "p", Name: "Parent", Milestones: []domain.ProjectMilestone{
		{ID: strings.Repeat("m", 190), ProjectID: "p", Name: "Old mirror"},
	}}
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordRow(ctx, tx, w.URLKey, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, p)

	// An older writer can still update just the parent during dual write.
	// The stale mirror must neither appear as a collection nor win the read.
	p.Milestones[0].Name = "Current parent"
	tx = projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	for _, phase := range []int{projectSplitDualWrite, projectSplitBackfill} {
		if phase == projectSplitBackfill {
			tx = projectSplitTx(t, f)
			if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: projectSplitDualWrite}, projectSplitState{phase: phase}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		probe := scaleResidentProbe(f.SQLiteStore)
		if err := probe.loadResidentWorkspaces(ctx); err != nil {
			t.Fatalf("phase %d policy: %v", phase, err)
		}
		if policy, ok := probe.storedWorkspace(w.URLKey); !ok || len(policy.Projects) != 0 {
			t.Fatal("project data leaked into resident policy")
		}

		reopened, err := OpenDatabaseContext(ctx, config)
		if err != nil {
			t.Fatalf("phase %d startup: %v", phase, err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		source, err := reopened.retainMetadataLogicalSource(ctx, w.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
		source.Release()
		if err != nil || len(data.Projects) != 1 || data.Projects[0].ID != p.ID || len(data.Projects[0].Milestones) != 1 || data.Projects[0].Milestones[0].Name != p.Milestones[0].Name {
			t.Fatalf("phase %d did not recover the current parent: %v", phase, err)
		}
		shapes := rolloutCollectionShapes(t, reopened, w.URLKey)
		if shapes["projects"] != "array" || shapes[projectMilestoneField] != "" || scaleHead(t, f) != head {
			t.Fatal("recovery changed the manifest or journal")
		}
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("recovery must leave the stale mirror for verification: %v", err)
	}
}

func TestProjectSplitRecoveryRejectsUnknown(t *testing.T) {
	f := verifiedProjectFixture(t, domain.Project{ID: "p", Milestones: []domain.ProjectMilestone{{ID: "m"}}})
	w := f.data.Workspace
	for _, name := range []string{"another field", "case alias", "trailing space", "phase zero", "compact", "complete", "missing phase", "missing projects", "manifest", "inline", "incomplete catalog"} {
		t.Run(name, func(t *testing.T) {
			probe := scaleResidentProbe(f.SQLiteStore)
			// Isolate root rejection from the independent catalog check.
			probe.metadataResidency.requireCoverage = name == "incomplete catalog"
			ctx, release, err := probe.admitMetadataWork(t.Context(), metadataPolicyBytes+2<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			switch name {
			case "another field", "case alias", "trailing space":
				field := map[string]string{"another field": "unknownProjectRows", "case alias": "projectmilestones", "trailing space": projectMilestoneField + " "}[name]
				journalScalePut(t, tx, w.URLKey, field, "extra", map[string]string{"id": "extra"})
			case "phase zero":
				_, err = tx.ExecContext(ctx, "UPDATE project_split_state SET phase=0,checkpoint='' WHERE workspace_id=?", w.ID)
			case "compact", "complete":
				phase := projectSplitCompact
				if name == "complete" {
					phase = projectSplitComplete
				}
				_, err = tx.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", phase, w.ID)
			case "missing phase":
				_, err = tx.ExecContext(ctx, "DELETE FROM project_split_state WHERE workspace_id=?", w.ID)
			case "incomplete catalog":
				_, err = tx.ExecContext(ctx, "UPDATE metadata_catalog_collections SET phase=1 WHERE workspace_key=? AND field=?", w.URLKey, projectMilestoneField)
			default:
				var raw []byte
				if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", w.URLKey).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var root map[string]json.RawMessage
				if err := json.Unmarshal(raw, &root); err != nil {
					t.Fatal(err)
				}
				shapes := map[string]string{}
				if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
					t.Fatal(err)
				}
				switch name {
				case "missing projects":
					delete(shapes, "projects")
				case "manifest":
					shapes[projectMilestoneField] = "array"
				case "inline":
					root[projectMilestoneField] = json.RawMessage("[]")
				}
				root[metadataCollectionsKey], err = json.Marshal(shapes)
				if err != nil {
					t.Fatal(err)
				}
				raw, err = json.Marshal(root)
				if err != nil {
					t.Fatal(err)
				}
				_, err = tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", raw, w.URLKey)
			}
			if err != nil {
				t.Fatal(err)
			}
			if name == "compact" || name == "complete" {
				// The policy reader excludes all projects, including the
				// independent milestone rows. Only the logical reader is
				// responsible for decoding and validating the parent.
				data, _, _, err := probe.readResidentWorkspace(ctx, tx, w.URLKey)
				if err != nil || len(data.Projects) != 0 {
					t.Fatalf("policy read hydrated projects or failed: %v", err)
				}
				source, err := probe.readRawMetadataLogicalSourceValidated(ctx, tx, w.URLKey)
				if source != nil {
					defer source.Release()
				}
				if name == "complete" {
					if source != nil || !errors.Is(err, errProjectSplitMismatch) {
						t.Fatalf("legacy parent accepted in complete phase: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				data, err = source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
				if err != nil || len(data.Projects) != 1 || len(data.Projects[0].Milestones) != 1 || data.Projects[0].Milestones[0].ID != "m" {
					t.Fatalf("mixed phase lost a milestone: %v", err)
				}
				return
			}
			if _, _, _, err := probe.readResidentWorkspace(ctx, tx, w.URLKey); !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Errorf("policy recovery: %v", err)
			}
			source, err := probe.readRawMetadataLogicalSourceValidated(ctx, tx, w.URLKey)
			if source != nil {
				source.Release()
			}
			if !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Errorf("logical recovery: %v", err)
			}
		})
	}
}
