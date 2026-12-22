package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestLiveProjectAccessTeamReuse(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, _ := rotationMember(t, f, true)
	reader := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	// Put the reader one summary revision behind. A source obtained for
	// the new authority must use the literal SQL directory, including
	// absent defaults. No test-only injection of the proof slot.
	writer := coldIncrementalReloadedView(t, f, ws)
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "peer revision", nil); err != nil {
		t.Fatal(err)
	}
	v, epoch, err := reader.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || epoch == "" {
		t.Fatal("missing authority", err)
	}
	src, err := reader.ReadEventPolicySource(ctx, ws, v)
	if err != nil || src.installed {
		t.Fatal("expected SQL event policy", err)
	}
	resolve := func(ctx context.Context, src *EventPolicySource, id string, wantScan bool) EventAccess {
		t.Helper()
		teams, subjects, proofs, combined := 0, 0, 0, 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			stamp := strings.HasPrefix(q, "SELECT "+metadataStampColumns)
			coverage := strings.Contains(q, "FROM record_journal_coverage")
			if stamp || coverage {
				proofs++
			}
			if stamp && coverage && strings.Contains(q, "FROM workspace_authz_epochs") {
				combined++
			}
			if strings.Contains(q, "field='teams'") {
				teams++
			}
			if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
				subjects++
			}
		})
		a, err := reader.ResolveLiveProjectAccess(observed, src, v, epoch, id, nil)
		if err != nil || subjects != 1 || (teams > 0) != wantScan {
			t.Fatalf("team queries=%d principal queries=%d want scan=%t err=%v", teams, subjects, wantScan, err)
		}
		t.Logf("team scan=%t stamp or coverage statements=%d combined=%d", wantScan, proofs, combined)
		if proofs != 1 || combined != 1 {
			t.Errorf("expected a single statement for revision, epoch and coverage")
		}
		return a
	}
	resolve(ctx, src, f.data.Viewer.ID, true)
	again := reader.db.appCapture.Load()
	got := resolve(ctx, src, member.ID, again)
	fresh, err := reader.ResolveAccess(ctx, ws, member.ID, nil)
	if err != nil || got.PrincipalID != member.ID || got.policy.metadata.ViewerRole != "member" || got.CredentialScope != fresh.CredentialScope || !reflect.DeepEqual(got.policy.metadata, fresh.policy.metadata) {
		t.Fatal("different member scope", err)
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws); err != nil {
		t.Fatal(err)
	}
	_, gap := reader.ResolveLiveProjectAccess(ctx, src, v, epoch, member.ID, nil)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(gap, ErrRecordJournalCoverage) {
		t.Fatal("covered source reused after withdrawal", gap)
	}
	other := *src
	// Even an identical copy cannot read or replace the owner's proof.
	resolve(ctx, &other, member.ID, true)
	resolve(ctx, src, member.ID, again)
	other.metadata.Teams = slices.Clone(src.metadata.Teams)
	other.metadata.Teams[0].Key += "-other"
	if _, err := reader.ResolveLiveProjectAccess(ctx, &other, v, epoch, member.ID, nil); !errors.Is(err, ErrEventAccessStale) {
		t.Fatal("copied source reused proof", err)
	}
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "advance metadata", nil); err != nil {
		t.Fatal(err)
	}
	resolve(ctx, src, member.ID, true)
	// Exercise concurrent hits and replacement on a freshly advanced stamp.
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "advance again", nil); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{f.data.Viewer.ID, member.ID} {
		go func() {
			<-start
			a, err := reader.ResolveLiveProjectAccess(ctx, src, v, epoch, id, nil)
			if err == nil && (a.PrincipalID != id || a.source != src || a.AuthzEpoch != epoch) {
				err = errors.New("incorrect principal or policy binding")
			}
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	resolve(ctx, src, member.ID, again)
	if reader.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("leaked work")
	}
}
