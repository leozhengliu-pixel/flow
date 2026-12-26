package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// budgetHoldContext admits a test's stand-in for concurrent work as a write,
// which may hold the whole work budget (reads cannot use the write reserve).
func budgetHoldContext(t *testing.T) context.Context {
	t.Helper()
	return store.WithWriteReserveForTesting(context.Background())
}

type writeAdmissionResponse struct {
	status                int
	retryAfter, timing    string
	body                  string
	elapsed               time.Duration
	refusedStage, refused string
}

func writeAdmissionRequest(t *testing.T, client *http.Client, method, url, workspace string, input any) writeAdmissionResponse {
	t.Helper()
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if workspace != "" {
		req.Header.Set("X-Workspace-Key", workspace)
	}
	started := time.Now()
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := writeAdmissionResponse{status: res.StatusCode, retryAfter: res.Header.Get("Retry-After"),
		timing: strings.Join(res.Header.Values("Server-Timing"), ", "), body: string(raw), elapsed: time.Since(started)}
	for _, entry := range res.Header.Values("Server-Timing") {
		if strings.HasPrefix(entry, "write-refused;desc=") {
			desc := strings.Trim(strings.TrimPrefix(entry, "write-refused;desc="), `"`)
			out.refusedStage, out.refused, _ = strings.Cut(desc, " ")
		}
	}
	return out
}

// Reads that hold every byte of the metadata work budget they may take do not
// refuse a person's small write: it is admitted from the write reserve at
// once. When writes too hold the whole budget, the write is refused within its
// retry wait with a retryable 503 naming the admission stage and the cause,
// and nothing is written.
func TestWriteAdmissionReadsSaturatingWorkBudget(t *testing.T) {
	peers, f, _, _ := scaleActivationHTTPPeers(t)
	peer := peers[0]
	repo, workspace, team := peer.service.store, f.data.Workspace.URLKey, f.data.Teams[0].ID
	restore := store.SetMetadataWorkRetryWaitForTesting(300 * time.Millisecond)
	defer restore()
	create := func(title string) writeAdmissionResponse {
		return writeAdmissionRequest(t, f.admin, http.MethodPost, peer.URL+"/api/documents", workspace, map[string]any{"title": title, "teamIds": []string{team}})
	}
	if got := create("Warm up"); got.status != http.StatusCreated {
		t.Fatalf("an idle create = %d %s", got.status, got.body)
	}

	releaseReads, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseReads()
	if release, err := repo.HoldMetadataReadWorkForTesting(1); err == nil {
		release()
		t.Fatal("the reads did not saturate the budget")
	}
	got := create("While reads saturate the budget")
	if got.status != http.StatusCreated || got.elapsed > 5*time.Second || got.refused != "" {
		t.Fatalf("a small create while reads held the budget = %d after %s (refused %s/%s): %s", got.status, got.elapsed, got.refusedStage, got.refused, got.body)
	}

	// Writes hold the rest: nothing is left for this one.
	releaseWrites, err := repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrites()
	before := loadErrorsEventCount(t, repo, "document.created")
	got = create("While writes hold the budget")
	if got.status != http.StatusServiceUnavailable || got.retryAfter == "" || got.elapsed > 10*time.Second {
		t.Fatalf("a create against a held budget = %d after %s, Retry-After %q: %s", got.status, got.elapsed, got.retryAfter, got.body)
	}
	if got.refused != "work_budget" || (got.refusedStage != "write.work_wait" && got.refusedStage != "metadata.work.admission") {
		t.Fatalf("the refusal named %q/%q (Server-Timing %q)", got.refusedStage, got.refused, got.timing)
	}
	if after := loadErrorsEventCount(t, repo, "document.created"); after != before {
		t.Fatalf("a refused create wrote %d documents", after-before)
	}
	releaseWrites()
	releaseReads()
	if got := create("After the work ended"); got.status != http.StatusCreated {
		t.Fatalf("a create after the work ended = %d %s", got.status, got.body)
	}
}

func TestWriteAdmissionProjectIssueCreateWithSaturatedReads(t *testing.T) {
	peers, f, _, project := scaleActivationHTTPPeers(t)
	peer := peers[0]
	repo, workspace, team := peer.service.store, f.data.Workspace.URLKey, f.data.Teams[0].ID
	release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const title = "Project issue while readers hold their share"
	created := authRequest[domain.Issue](t, f.admin, http.MethodPost, peer.URL+"/api/issue-records", map[string]string{
		"title": title, "teamId": team, "projectId": project,
	}, workspace, http.StatusCreated)
	release()
	if err := peers[1].service.store.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	issue := authRequest[domain.Issue](t, f.admin, http.MethodGet, peers[1].URL+"/api/issue-records/"+created.ID, nil, workspace, http.StatusOK)
	if issue.Title != title || issue.Team.ID != team || issue.Project == nil || issue.Project.ID != project {
		t.Fatalf("persisted issue %s has title %q, team %s and project %+v", issue.ID, issue.Title, issue.Team.ID, issue.Project)
	}
}

// A write that waits for the write lock past its admission deadline is
// refused with a retryable 503 naming write.lock_wait.
func TestWriteAdmissionLockWaitIsBounded(t *testing.T) {
	peers, f, _, project := scaleActivationHTTPPeers(t)
	peer := peers[0]
	repo, workspace := peer.service.store, f.data.Workspace.URLKey
	restore := store.SetInteractiveWriteAdmissionBudgetForTesting(time.Second)
	defer restore()
	beforeHead, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := loadErrorsEventCount(t, repo, "project.updated")
	release := repo.HoldWriteLockForTesting()
	defer release()
	got := writeAdmissionRequest(t, f.admin, http.MethodPatch, peer.URL+"/api/projects/"+project, workspace, map[string]any{"name": "Behind a held lock"})
	release()
	if got.status != http.StatusServiceUnavailable || got.retryAfter == "" {
		t.Fatalf("a project edit behind a held write lock = %d, Retry-After %q: %s", got.status, got.retryAfter, got.body)
	}
	if got.elapsed > 6*time.Second {
		t.Fatalf("the refusal took %s", got.elapsed)
	}
	if after := loadErrorsEventCount(t, repo, "project.updated"); after != before {
		t.Fatalf("a refused edit recorded %d project updates", after-before)
	}
	if got.refusedStage != "write.lock_wait" || got.refused != "write_lock_busy" || !strings.Contains(got.timing, "write-lock;dur=") {
		t.Fatalf("the refusal named %q/%q (Server-Timing %q)", got.refusedStage, got.refused, got.timing)
	}
	if head, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID); err != nil || head != beforeHead {
		t.Fatalf("refused edit changed journal head from %s to %s: %v", beforeHead, head, err)
	}
	projectRoute := "/api/projects/" + project
	readPeer := func(name string) {
		t.Helper()
		if err := peers[1].service.store.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		got := authRequest[domain.Project](t, f.admin, http.MethodGet, peers[1].URL+projectRoute, nil, workspace, http.StatusOK)
		if got.ID != project || got.Name != name {
			t.Fatalf("reloaded project = %s/%q, want %s/%q", got.ID, got.Name, project, name)
		}
	}
	readPeer("Activation project")
	if got := writeAdmissionRequest(t, f.admin, http.MethodPatch, peer.URL+projectRoute, workspace, map[string]any{"name": "After lock release"}); got.status != http.StatusOK {
		t.Fatalf("retry after lock release = %d: %s", got.status, got.body)
	}
	readPeer("After lock release")
	if head, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID); err != nil || head == beforeHead {
		t.Fatalf("successful retry did not advance journal head: %s, %v", head, err)
	}
}

// A long background write (as a scheduled workflow run is) that holds the
// write lock gives it back to a person's write at its next checkpoint: the
// write is made promptly instead of after the background write.
func TestWriteAdmissionInterleavesWithLongBackgroundWrite(t *testing.T) {
	peers, f, _, project := scaleActivationHTTPPeers(t)
	peer := peers[0]
	repo, workspace := peer.service.store, f.data.Workspace.URLKey
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	locked := make(chan struct{})
	type outcome struct {
		yields int
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		yields, err := repo.RunBackgroundWriteForTesting(ctx, time.Minute, 50*time.Millisecond, locked)
		done <- outcome{yields, err}
	}()
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("the background write never took the lock")
	}
	before := store.BackgroundWriteYieldsForTesting()
	got := writeAdmissionRequest(t, f.admin, http.MethodPatch, peer.URL+"/api/projects/"+project, workspace, map[string]any{"name": "Beside a background write"})
	if got.status != http.StatusOK || got.elapsed > 5*time.Second {
		t.Fatalf("a project edit beside a long background write = %d after %s: %s", got.status, got.elapsed, got.body)
	}
	if store.BackgroundWriteYieldsForTesting() == before {
		t.Fatal("the project edit did not wait for the background write to yield")
	}
	cancel()
	select {
	case result := <-done:
		if result.yields == 0 {
			t.Fatalf("the background write never yielded (%v)", result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the background write did not end")
	}
	if err := peers[1].service.store.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	stored := authRequest[domain.Project](t, f.admin, http.MethodGet, peers[1].URL+"/api/projects/"+project, nil, workspace, http.StatusOK)
	if stored.ID != project || stored.Name != "Beside a background write" {
		t.Fatalf("reloaded project has id %s and name %q", stored.ID, stored.Name)
	}
}

// Session and account reads answer promptly while metadata reads and writes
// hold the work budget, every metadata read and projection slot, and the
// write lock.
func TestWriteAdmissionSessionReadsStayFastUnderMetadataLoad(t *testing.T) {
	peers, f, _, _ := scaleActivationHTTPPeers(t)
	peer := peers[0]
	repo := peer.service.store
	releaseWork, err := repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWork()
	for _, gate := range []*metadataReadGate{peer.service.metadataGate, peer.service.projectionGate} {
		for range cap(gate.slots) {
			gate.slots <- struct{}{}
		}
		defer func() {
			for range cap(gate.slots) {
				<-gate.slots
			}
		}()
	}
	releaseLock := repo.HoldWriteLockForTesting()
	defer releaseLock()
	for _, path := range []string{"/api/auth/session", "/api/account/bootstrap"} {
		got := writeAdmissionRequest(t, f.admin, http.MethodGet, peer.URL+path, "", nil)
		if got.status != http.StatusOK || got.elapsed > 2*time.Second {
			t.Fatalf("GET %s under metadata load = %d after %s: %s", path, got.status, got.elapsed, got.body)
		}
	}
}

func TestWriteAdmissionUnconfirmedCommit(t *testing.T) {
	for _, outcome := range []string{"refused", "unconfirmed", "detached", "protocol", "context"} {
		t.Run(outcome, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
			repo := f.repository
			const route = "/api/workspace/preferences"
			aggregate := idgen.New("admission-")
			logs := captureChatLogs(t)
			stages := newSlowRequestLog(t, time.Nanosecond, route)
			handler := markInteractiveWrites(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, _ := repo.WithMetadataReadDemand(r.Context())
				release, err := repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting())
				if err != nil {
					t.Fatal(err)
				}
				free, err := repo.RetainDocumentSnapshot(ctx, 4096)
				release()
				if free != nil {
					free()
				}
				if _, cause := store.WriteAdmissionFrom(ctx).Refusal(); !store.MetadataWorkContended(err) || cause != "work_budget" {
					t.Fatalf("first attempt: %v, cause %q", err, cause)
				}
				if outcome != "refused" {
					// The legacy workspace writer publishes through its parent
					// and need not capture a metadata stamp on this transaction.
					repo.SetWriteCommitForTesting(t, false, nil, loseUploadReply, false)
					retry := r.Context()
					if outcome == "detached" || outcome == "protocol" {
						retry = t.Context()
					}
					err = repo.MutateWorkspace(workspaceFixtureContext(retry), f.data.Workspace.URLKey, "workspace_preferences.updated", aggregate, nil, func(data *domain.Bootstrap) error {
						data.Workspace.Name += " updated"
						return nil
					})
					if !store.MayHaveCommitted(err) {
						t.Fatalf("expected an unconfirmed commit, got %v", err)
					}
				}
				switch outcome {
				case "protocol":
					w.Header().Set("Retry-After", "1")
					writeSCIMRequestError(w, err)
				case "context":
					// A later failure carries no commit outcome of its own.
					if !store.WriteMayHaveCommitted(r.Context()) {
						t.Fatal("missing request commit mark")
					}
					writeSCIMRequestError(w, context.DeadlineExceeded)
				default:
					writeStoreFailure(w, err, "write failed")
				}
			}))
			ctx := stages.rec.BeginRequest(t.Context(), route, http.MethodPatch)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPatch, route, nil))
			stages.rec.EndRequest(ctx, w.Code, false, int64(w.Body.Len()))
			want := outcome == "refused"
			if !want {
				events, err := repo.Events(t.Context(), aggregate)
				if err != nil || len(events) != 1 || events[0].Type != "workspace_preferences.updated" {
					t.Fatalf("committed workspace events=%d err=%v", len(events), err)
				}
			}
			message := "write_unconfirmed"
			if outcome == "protocol" {
				message = writeUnconfirmedMessage
			} else if outcome == "context" {
				message = databaseUnavailableMessage
			}
			if w.Code != http.StatusServiceUnavailable || (w.Header().Get("Retry-After") != "") != want || strings.Contains(w.Body.String(), message) == want {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			timing := strings.Join(w.Header().Values("Server-Timing"), ",")
			if strings.Contains(timing, "write-refused") != want {
				t.Errorf("timing %q", timing)
			}
			if !stages.has(t, route) || stages.has(t, "flow.stage.write.refused_us") != want {
				t.Error("unexpected write.refused stage")
			}
			if count := len(logs.records(t, "write refused")); (count == 1) != want || count > 1 {
				t.Errorf("refusal logs: %d", count)
			}
		})
	}
}
