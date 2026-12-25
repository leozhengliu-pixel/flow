package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Wait inside the writer's commit, after journal work and before the audit
// and revision flush. An earlier refusal does not exercise the final check.
func expireSessionDuringFlush(t *testing.T, f scaleFixture, token string) func(string, string) {
	t.Helper()
	expires := time.Now().Add(3 * time.Second)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(expires), tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	var flushed int
	hooks := &commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[f.data.Workspace.URLKey] == nil {
			return
		}
		if !time.Now().Before(expires) {
			t.Fatal("session expired before the flush")
		}
		flushed++
		time.Sleep(time.Until(expires))
	}}
	old := f.db.commitHooks.Swap(hooks)
	t.Cleanup(func() { f.db.commitHooks.Store(old) })
	return func(event, id string) {
		t.Helper()
		var events int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", f.data.Workspace.ID, event, id).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if flushed != 1 || events != 0 {
			t.Fatalf("flushes=%d events=%d", flushed, events)
		}
	}
}

func TestDocumentSaveSessionExpiresDuringFlush(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	const ref = "ci-doc-0"
	ctx := withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), ref)
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	edit := residentDocumentEdit{store: view, workspace: ws, eventType: "document.updated", optimistic: true,
		profile: &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: token}}}
	defer edit.release()
	check := expireSessionDuringFlush(t, f, token)
	if err := edit.prepare(ctx, nil, func(data *domain.Bootstrap) (string, error) {
		data.Documents[0].Title = "Late edit"
		return ref, nil
	}, false); err != nil {
		t.Fatal(err)
	}
	// Exercise the transaction directly so the request timeout cannot
	// substitute for session expiry.
	var outcome residentWriteOutcome
	err = edit.commitRows(ctx, &outcome, false)
	check(edit.eventType, ref)
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, ref).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var doc domain.Document
	if decodeErr := unmarshalMetadataRecord(raw, &doc); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if !errors.Is(err, ErrAuthExpired) || outcome.written || doc.Title != "Doc 0" {
		t.Fatalf("save=%v written=%t title=%q", err, outcome.written, doc.Title)
	}
}

func TestSummaryFallbackSessionExpiresDuringFlush(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
	ctx = context.WithValue(ctx, summaryFallbackKey{}, summaryFallback{project: summaryProjectID})
	check := expireSessionDuringFlush(t, f, token)
	summary := "Late edit"
	err := view.MutateWorkspaceScopedWithAggregate(ctx, ws, "project.updated", domain.ProjectMutationInput{Summary: &summary}, MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}, func(data *domain.Bootstrap) (string, error) {
		data.Projects[0].Summary = summary
		return summaryProjectID, nil
	})
	check("project.updated", summaryProjectID)
	if !errors.Is(err, ErrAuthForbidden) || documentPointStoredProject(t, f, summaryProjectID).Summary != "" {
		t.Fatalf("summary after session expiry: %v", err)
	}
}

func TestSummaryFallbackSessionDuration(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET created_at=? WHERE token_hash=?", formatStoredTime(time.Now().Add(-31*24*time.Hour)), tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
	ctx = context.WithValue(ctx, summaryFallbackKey{}, summaryFallback{project: summaryProjectID})
	summary := "Expired"
	err := view.MutateWorkspaceScopedWithAggregate(ctx, ws, "project.updated", domain.ProjectMutationInput{Summary: &summary}, MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}, func(data *domain.Bootstrap) (string, error) {
		data.Projects[0].Summary = summary
		return summaryProjectID, nil
	})
	if !errors.Is(err, ErrAuthForbidden) || documentPointStoredProject(t, f, summaryProjectID).Summary != "" {
		t.Fatalf("summary after session duration: %v", err)
	}
}
