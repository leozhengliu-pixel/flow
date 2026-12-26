package store

import (
	"context"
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
