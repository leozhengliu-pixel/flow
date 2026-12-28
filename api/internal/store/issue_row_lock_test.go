package store

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

// TestIssueDirectLockFieldInventory classifies every field of
// domain.IssueUpdateInput against issueRowWrite.plainDirectLock so a newly
// added field cannot silently bypass the seed/reference lock path.
func TestIssueDirectLockFieldInventory(t *testing.T) {
	excluded := []string{
		"TeamID", "StateID", "ProjectID", "ProjectMilestoneID", "CycleID", "LabelIDs", "ParentID", "AddedLabelIDs", "RemovedLabelIDs", "AddedLabelsRaw", "RemovedLabelsRaw", "ClearLabels",
	}
	plain := []string{
		"ExpectedVersion", "Title", "Description", "DescriptionState", "DescriptionData", "ContentState",
		"ExpectedDocumentVersion", "DocumentUpdateIDs", "Priority", "Estimate", "AssigneeID", "DelegateID",
		"DueDate", "SLABreachesAt", "SLAType", "SubscriberIDs", "Archived", "SortOrder", "Icon",
		"Recurrence", "NextOccurrenceAt", "SnoozedUntil",
		"AddedSubscriberIDs", "RemovedSubscriberIDs", "AddedSubscribersRaw", "RemovedSubscribersRaw", "ClearSubscribers",
	}
	if !(&issueRowWrite{}).plainDirectLock() {
		t.Fatal("empty issueRowWrite must allow plainDirectLock")
	}
	typ := reflect.TypeFor[domain.IssueUpdateInput]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		isExcluded, isPlain := slices.Contains(excluded, field.Name), slices.Contains(plain, field.Name)
		if isExcluded == isPlain {
			t.Errorf("classify IssueUpdateInput.%s as excluded or plain for direct locking", field.Name)
			continue
		}
		var input domain.IssueUpdateInput
		val := reflect.ValueOf(&input).Elem().Field(i)
		switch field.Type.Kind() {
		case reflect.Pointer:
			val.Set(reflect.New(field.Type.Elem()))
		case reflect.Map:
			val.Set(reflect.MakeMap(field.Type))
		case reflect.Slice:
			val.Set(reflect.MakeSlice(field.Type, 1, 1))
		default:
			t.Fatalf("unexpected field kind %s", field.Type)
		}
		got := (&issueRowWrite{input: input}).plainDirectLock()
		if got == isExcluded {
			t.Errorf("IssueUpdateInput.%s: plainDirectLock=%v want=%v", field.Name, got, !isExcluded)
		}
	}
	if (&issueRowWrite{scope: IssueMutationScope{IncludeFamily: true}}).plainDirectLock() {
		t.Error("IncludeFamily must disable plainDirectLock")
	}
	if (&issueRowWrite{scope: IssueMutationScope{NewParentID: "p"}}).plainDirectLock() {
		t.Error("NewParentID must disable plainDirectLock")
	}
	if (&issueRowWrite{extraRefs: map[RecordKey]bool{{"states", "s1"}: true}}).plainDirectLock() {
		t.Error("extraRefs must disable plainDirectLock")
	}
	if (&issueRowWrite{extraIssues: map[string]bool{"i2": true}}).plainDirectLock() {
		t.Error("extraIssues must disable plainDirectLock")
	}
}

// TestLockedIssueBytesInterveningWriteFallback checks the fallback to
// SELECT data FROM issue_records when an intervening write modifies
// issue_records inside the same transaction after FOR UPDATE.
func TestLockedIssueBytesInterveningWriteFallback(t *testing.T) {
	f := newIssueRowFixture(t)
	ws := f.workspace
	issue := f.issue

	tx, err := f.view.db.BeginTx(t.Context(), f.view.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	locked, err := readIssueRows(t.Context(), tx, ws, []string{issue.ID}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	prior := lockedIssueRows{tx, ws, tx.metadataWrites, locked}
	staleRaw := locked[issue.ID]

	// Intervening write to issue_records inside the same tx changes priority.
	var modified domain.Issue
	if err := json.Unmarshal(staleRaw, &modified); err != nil {
		t.Fatal(err)
	}
	modified.Priority = 4
	modifiedRaw, err := json.Marshal(modified)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `UPDATE issue_records SET priority=?,data=? WHERE workspace_key=? AND id=?`, 4, modifiedRaw, ws, issue.ID); err != nil {
		t.Fatal(err)
	}
	if tx.metadataWrites == prior.writes {
		t.Fatal("expected tx.metadataWrites to advance after intervening issue_records UPDATE")
	}

	reread := false
	obsCtx := WithSQLStatementObserver(withIssueRecordWriteAdmission(t.Context(), f.view), func(q string) {
		if q == "SELECT data FROM issue_records WHERE workspace_key=? AND id=?" {
			reread = true
		}
	})
	next := modified
	next.Title = "After intervening write"
	next.Version = modified.Version + 1

	if err := f.view.writeIssueRecordLocked(obsCtx, tx, ws, next, prior); err != nil {
		t.Fatal(err)
	}
	if !reread {
		t.Error("expected fallback SELECT data FROM issue_records after intervening write")
	}
}

// A matching revision alone cannot certify an installed label directory marked behind.
func TestIssueLabelIntentBehindDirectory(t *testing.T) {
	f := newIssueRowFixture(t)
	ctx := WithWriteAuthority(f.ctx, nil)
	source, err := f.view.retainMetadataLogicalSource(ctx, f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	stamp, err := readMetadataStamp(ctx, f.view.db, f.workspace)
	if err != nil || source.committedStamp() != stamp {
		t.Fatalf("fixture revision mismatch: %v", err)
	}
	source.behind.Store(true)
	calls := 0
	_, err = f.update(ctx, domain.IssueUpdateInput{AddedLabelIDs: []string{"ci-label-0"}}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		calls++
		if f.view.WorkspaceNeedsRefresh(f.workspace) || !slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == "ci-label-0" }) {
			t.Error("label callback needs a current directory")
		}
		return ErrNoMutation
	})
	if err != nil || calls != 1 {
		t.Fatalf("callbacks=%d err=%v", calls, err)
	}
}
