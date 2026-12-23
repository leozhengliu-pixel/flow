package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The sign-in policy read from SQL is the one a load of the workspace gives,
// also for settings that are older than its fields.
func TestAuthenticationPolicyOfOldSettings(t *testing.T) {
	type policy struct {
		twoFactor, noBypass, email, google bool
		days                               int
	}
	of := func(s domain.WorkspaceSettings) policy {
		return policy{s.RequireTwoFactor, s.DisableAdminBypass, s.EmailAuthEnabled, s.GoogleAuthEnabled, s.SessionDurationDays}
	}
	stored := policy{twoFactor: true, noBypass: true, email: true, days: 14}
	for _, tc := range []struct {
		name   string
		change string
		want   policy
	}{
		{name: "rows", want: stored},
		{name: "without the fields", change: `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND record_key IN ('requireTwoFactor','disableAdminBypass','emailAuthEnabled','googleAuthEnabled','sessionDurationDays')`, want: of(defaultWorkspaceSettings())},
		{name: "no settings", change: `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings'`, want: of(defaultWorkspaceSettings())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, workspace := t.Context(), f.data.Workspace.URLKey
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
				s := &data.WorkspaceSettings
				s.RequireTwoFactor, s.DisableAdminBypass, s.EmailAuthEnabled, s.GoogleAuthEnabled, s.SessionDurationDays = stored.twoFactor, stored.noBypass, stored.email, stored.google, stored.days
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.change != "" {
				if _, err := f.db.ExecContext(ctx, tc.change, workspace); err != nil {
					t.Fatal(err)
				}
			}
			f.dropResidentWorkspace(workspace)
			check := func(copy string) {
				t.Helper()
				settings, err := f.AuthenticationPolicySettings(ctx, workspace)
				if err != nil || of(settings) != tc.want {
					t.Errorf("%s: %+v, %v, want %+v", copy, of(settings), err, tc.want)
				}
			}
			check("no installed copy")
			if err := f.ReloadAllWorkspaces(ctx); err != nil {
				t.Fatal(err)
			}
			if loaded, found := f.WorkspaceSettingsMetadata(workspace); !found || of(loaded.WorkspaceSettings) != tc.want {
				t.Errorf("loaded: %v %+v, want %+v", found, of(loaded.WorkspaceSettings), tc.want)
			}
			check("installed copy")
			if _, err := f.AuthenticationPolicySettings(ctx, workspace+"-missing"); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("missing workspace: %v", err)
			}
		})
	}
}

// A repeated ID or one too long for a row keeps all cycles of a workspace in
// its root document. Their calendar links work like those of other cycles.
func TestCalendarOfCyclesWithoutRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  [2]string
	}{
		{"long ID", [2]string{strings.Repeat("long-cycle-", 20), "short-cycle"}},
		{"repeated ID", [2]string{"repeated-cycle", "repeated-cycle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, workspace := t.Context(), f.data.Workspace.URLKey
			tokens := [2]string{"first-token", "second-token"}
			now := time.Now().UTC().Truncate(time.Second)
			seed := func(change func(*domain.Bootstrap)) {
				t.Helper()
				if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.cycles", "", nil, func(data *domain.Bootstrap) error {
					change(data)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			seed(func(data *domain.Bootstrap) {
				for i, id := range tc.ids {
					data.Cycles = append(data.Cycles, domain.Cycle{ID: id, TeamID: f.data.Teams[0].ID, Number: i + 1, Name: tokens[i], StartsAt: now, EndsAt: now.Add(time.Hour), CalendarToken: tokens[i]})
				}
			})
			if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, workspace, "cycles"); err != nil || !inline {
				t.Fatalf("cycles in the root document: %v, %v", inline, err)
			}
			for i, id := range tc.ids {
				if cycle, found, err := f.CycleForCalendar(ctx, id, tokens[i]); err != nil || !found || cycle.Name != tokens[i] {
					t.Errorf("cycle %d: %v %q %v", i+1, found, cycle.Name, err)
				}
				if _, found, err := f.CycleForCalendar(ctx, id, "wrong"); err != nil || found {
					t.Errorf("cycle %d with a wrong token: %v %v", i+1, found, err)
				}
			}
			seed(func(data *domain.Bootstrap) {
				for i := range data.Cycles {
					if data.Cycles[i].CalendarToken == tokens[1] {
						data.Cycles[i].CalendarToken = ""
					}
				}
			})
			if _, found, err := f.storedCycleForCalendar(ctx, workspace, tc.ids[1], tokens[1]); err != nil || found {
				t.Errorf("withdrawn token: %v %v", found, err)
			}
			if _, found, err := f.storedCycleForCalendar(ctx, workspace, tc.ids[0], tokens[0]); err != nil || !found {
				t.Errorf("other token: %v %v", found, err)
			}
		})
	}
}
