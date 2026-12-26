package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestStandaloneProjectCreate(t *testing.T) {
	checkStandaloneWrite(t, 1, 12, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		input := domain.ProjectMutationInput{TeamIDs: []string{f.data.Teams[0].ID}}
		return func(ctx context.Context) error {
			ctx = WithProjectResourceSession(ctx, f.token, allowProjectFixtureMethod)
			return f.view.CreateProjectRecord(ctx, f.ws, input, func(data *domain.Bootstrap, pos *float64) (string, error) {
				if pos == nil {
					t.Fatal("expected a position")
				}
				now := time.Now().UTC()
				id := idgen.New("project_")
				data.Projects = []domain.Project{{ID: id, Name: "Created", Position: *pos, TeamIDs: input.TeamIDs, CreatedAt: now, UpdatedAt: now}}
				return id, nil
			})
		}
	})
}

func TestStandaloneProjectCreateOrder(t *testing.T) {
	f := newStandaloneFixture(t)
	ctx, cancel := context.WithTimeout(f.actor(t), 10*time.Second)
	defer cancel()
	ctx = WithProjectResourceSession(ctx, f.token, allowProjectFixtureMethod)
	var positions []float64
	err := pointProjectCreate(ctx, f.view, f.ws, "created-last", func(position float64) error {
		positions = append(positions, position)
		if len(positions) == 1 {
			return pointProjectCreate(ctx, f.view, f.ws, "created-first", nil)
		}
		return nil
	})
	if err != nil || len(positions) != 2 || positions[1] != positions[0]+1 {
		t.Fatalf("positions=%v err=%v", positions, err)
	}
}

func TestStandaloneProjectCreateRevalidation(t *testing.T) {
	for _, change := range []string{"logout", "sign-in policy"} {
		t.Run(change, func(t *testing.T) {
			f := newStandaloneFixture(t)
			ctx, cancel := context.WithTimeout(f.actor(t), 10*time.Second)
			defer cancel()
			ctx = WithProjectResourceSession(ctx, f.token, allowProjectFixtureMethod)
			calls := 0
			const id = "project_revalidate"
			err := pointProjectCreate(ctx, f.view, f.ws, id, func(float64) error {
				calls++
				if calls != 1 {
					t.Fatal("callback repeated after session change")
				}
				if change == "logout" {
					return f.Logout(ctx, f.token)
				}
				tx, err := f.db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				journalScalePut(t, tx, f.ws, "workspaceSettings", "requireTwoFactor", true)
				return tx.Commit()
			})
			if !errors.Is(err, ErrAuthForbidden) || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			var count int
			err = f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.created' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&count)
			if err != nil || count != 0 {
				t.Fatalf("events=%d err=%v", count, err)
			}
		})
	}
}
