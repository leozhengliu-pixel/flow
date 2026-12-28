package main

import (
	"context"
	"errors"
	"net/http"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestTeamAlertRetriesBeforePosting(t *testing.T) {
	f := newEventLoopFixture(t, false)
	issue := authRequest[domain.Issue](t, f.platform.admin, http.MethodPost, f.platform.host.URL+"/api/issue-records", map[string]string{"title": "Discussion", "teamId": "scope-public"}, f.workspace, http.StatusCreated)
	posts := addCommentReceivers(t, f, issue.Team.ID, idgen.New("hook-"), idgen.New("loop-"))
	if err := f.reader.ReloadWorkspaceFromSQLForTesting(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	f.service.backgroundWork().stop()
	ctx := store.WithDeliveryWorkspace(t.Context(), f.platform.data.Workspace.ID)
	e := &routedEvent{workspace: f.workspace, event: domain.DomainEvent{Type: "comment.created", AggregateID: issue.ID}}
	for _, method := range []string{".IssueRecord", ".IntegrationOAuthTokens"} {
		for _, cause := range []error{syscall.ECONNRESET, errors.New("invalid record")} {
			fault := failSettingsRead(ctx, method, cause)
			err := f.service.dispatchTeamSlackEvent(fault, e)
			if !fault.fired.Load() || err == nil || errors.Is(err, store.ErrEventReceiversUnavailable) != (cause == syscall.ECONNRESET) || len(posts) != 0 {
				t.Fatalf("%s retry decision: %v", method, err)
			}
		}
	}
	if err := f.service.dispatchTeamSlackEvent(ctx, e); err != nil || len(posts) != 1 {
		t.Fatal("expected one post", err)
	}
}

type promptRefusal struct {
	context.Context
	refused bool
}

func (r *promptRefusal) Err() error {
	if calledFrom(".AdmitMetadataOutputValue") {
		r.refused = true
		return store.ErrMetadataWorkBudget
	}
	return r.Context.Err()
}

func TestCommentProposalAdmitsPromptBeforeClaim(t *testing.T) {
	s, _, data, issue, comment, calls := commentActionFixture(t)
	ctx := &promptRefusal{Context: store.ContextWithActor(t.Context(), data.Viewer)}
	s.generateCommentActions(ctx, data.Workspace.URLKey, issue.ID, comment.ID, data.Viewer)
	stored, err := s.store.ResourceComment(t.Context(), data.Workspace.URLKey, issue.ID, comment.ID)
	if err != nil || !ctx.refused || stored.ActionsGeneratedAt != nil || calls.Load() != 0 {
		t.Fatal("expected unclaimed comment", err)
	}
	for range 2 {
		if actions := generateTestCommentActions(t, s, data, issue, comment); len(actions) != 1 || calls.Load() != 1 {
			t.Fatal("expected one proposal")
		}
	}
}

func TestLoopEnqueueReturnsRecordedFailure(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID}
		run := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
		enqueue := failSettingsRead(t.Context(), ".agentRunByIdempotencyKey", syscall.ECONNRESET)
		lookup := failSettingsRead(enqueue, ".LoopRun", syscall.ECONNRESET)
		result, err := h.s.queueLoopRunOnWorker(lookup, data.Workspace.URLKey, loop, loopTrigger{}, run, h.s.loopLimits())
		if err != nil || !enqueue.fired.Load() || lookup.fired.Load() || result.ID != run.ID || result.Status != "failed" || result.FailureReason != "unavailable" {
			t.Fatalf("expected failed run, got %q %q %v", result.Status, result.FailureReason, err)
		}
		saved, err := repo.LoopRun(t.Context(), data.Workspace.URLKey, run.ID)
		if err != nil || saved.ID != run.ID || saved.Status != result.Status || saved.Error != result.Error {
			t.Fatal("unexpected saved result", err)
		}
	}
}

func TestLoopEnqueueChecksCommittedRun(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, data := workerRunFixture(t, repo)
		loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID}
		run := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
		fault := failSettingsRead(t.Context(), ".AgentRun", syscall.ECONNRESET)
		got, err := h.s.queueLoopRunOnWorker(fault, data.Workspace.URLKey, loop, loopTrigger{}, run, h.s.loopLimits())
		if err != nil || !fault.fired.Load() || got.ID != run.ID || got.Status != "running" {
			t.Fatal("expected the queued run to remain active", err)
		}
		runs, err := repo.SessionAgentRuns(t.Context(), data.Workspace.URLKey, run.ID, 5)
		if err != nil || len(runs) != 1 || runs[0].Status != store.AgentRunQueued {
			t.Fatal("expected one worker run", err)
		}
	}
}
