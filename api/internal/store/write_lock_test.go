package store

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A copy-on-write writer holds only the writer lock while its callback and
// transaction run: snapshot readers and the post-write sinks must not queue
// behind it, other writers must, and the result is visible once it returns.
func TestCopyOnWriteMutationDoesNotBlockReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	const workspace = "test-workspace"
	const aggregate = "writer-lock-fixture"
	scope := MetadataRecordScope{Fields: []string{"workspaceSettings"}}
	readTitle := func(repo *SQLiteStore) (string, error) {
		data, _, err := repo.WorkspaceMetadataScoped(t.Context(), workspace, scope)
		return data.WorkspaceSettings.WelcomeMessageTitle, err
	}
	before, err := readTitle(repo)
	if err != nil {
		t.Fatal(err)
	}
	workspaceID, err := repo.WorkspaceIDForKey(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.RecordJournalHead(t.Context(), workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	writeScope := MetadataRecordScope{Write: []RecordKey{{Kind: "workspaceSettings", ID: "welcomeMessageTitle"}}}
	writeTitle := func(ctx context.Context, title string, beforeWrite func()) error {
		return repo.MutateWorkspaceScoped(ctx, workspace, "workspace.agent_guidance_updated", aggregate, map[string]string{"title": title}, writeScope, func(data *domain.Bootstrap) error {
			if beforeWrite != nil {
				beforeWrite()
			}
			data.WorkspaceSettings.WelcomeMessageTitle = title
			return nil
		})
	}
	inside, release := make(chan struct{}), make(chan struct{})
	releaseWriter := sync.OnceFunc(func() { close(release) })
	defer releaseWriter()
	done := make(chan error, 1)
	go func() {
		done <- writeTitle(t.Context(), "Held writer", func() {
			close(inside)
			<-release
		})
	}()
	select {
	case <-inside:
	case err := <-done:
		t.Fatalf("writer exited before the callback: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not start its callback")
	}
	type outcome struct {
		title string
		err   error
	}
	read := make(chan outcome, 1)
	go func() {
		title, err := readTitle(repo)
		_ = repo.webhook()
		_ = repo.realtime()
		read <- outcome{title, err}
	}()
	select {
	case result := <-read:
		if result.err != nil || result.title != before {
			t.Fatalf("reader saw %q, %v during the write, want %q", result.title, result.err, before)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader waited for an in-flight copy-on-write writer")
	}
	deadline := time.Now().Add(50 * time.Millisecond)
	wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	interactive, admission := WithInteractiveWrite(wait, deadline)
	err = writeTitle(interactive, "Refused writer", func() { t.Error("refused writer ran its callback") })
	if !errors.Is(err, ErrWriteLockBusy) || time.Now().Before(deadline) {
		t.Fatalf("queued interactive write returned %v, want refusal at its admission deadline", err)
	}
	if _, waits := admission.LockWait(); waits != 1 {
		t.Fatalf("queued writer waited for the lock %d times", waits)
	}
	if current, err := repo.RecordJournalHead(t.Context(), workspaceID); err != nil || current != head {
		t.Fatalf("refused write changed journal head from %q to %q: %v", head, current, err)
	}
	writer := make(chan error, 1)
	go func() { writer <- writeTitle(t.Context(), "Second writer", nil) }()
	waitForWriteLockWaiting(t, &repo.writeMu.local, 1)
	select {
	case <-writer:
		t.Fatal("a second writer ran while the first held the writer lock")
	default:
	}
	releaseWriter()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-writer; err != nil {
		t.Fatal(err)
	}
	reloaded, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	for _, phase := range []struct {
		label  string
		source *SQLiteStore
	}{{"warm", repo}, {"reloaded", reloaded}} {
		label, source := phase.label, phase.source
		if title, err := readTitle(source); err != nil || title != "Second writer" {
			t.Fatalf("%s writes applied out of order: %q, %v", label, title, err)
		}
		events, next, err := source.EventsPage(t.Context(), workspaceID, aggregate, "", 3)
		if err != nil || len(events) != 2 || next != "" {
			t.Fatalf("%s persisted %d events, next=%q: %v", label, len(events), next, err)
		}
		previous, err := strconv.ParseInt(head, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		for i, payload := range []string{`{"title":"Held writer"}`, `{"title":"Second writer"}`} {
			cursor, err := source.RecordJournalEventSeq(t.Context(), events[i].ID)
			seq, parseErr := strconv.ParseInt(cursor, 10, 64)
			if err != nil || parseErr != nil || seq <= previous || string(events[i].Payload) != payload {
				t.Fatalf("%s event %d payload=%s cursor=%q after %d: %v, %v", label, i, events[i].Payload, cursor, previous, err, parseErr)
			}
			previous = seq
		}
		if current, err := source.RecordJournalHead(t.Context(), workspaceID); err != nil || current != strconv.FormatInt(previous, 10) {
			t.Fatalf("%s journal head %q, want last event cursor %d: %v", label, current, previous, err)
		}
	}
}
