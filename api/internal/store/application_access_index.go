package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// The indexes belong to immutable collection frames. A change to either
// team policy or registrations replaces just that frame's index. Keep the
// original walks for frames that don't fit the shared directory budget.
type applicationTeamIndex struct {
	teams   []domain.Team
	byID    map[string][]int
	idBytes int64
}

func applicationIndexValue(ctx context.Context, node metadataLogicalNode, reserve func(int64) error) (reflect.Value, error) {
	if node.cost > directoryIndexLimit/2 {
		return reflect.Value{}, errDirectoryIndexFull
	}
	if err := reserve(int64(node.cost)*2 + 64); err != nil {
		return reflect.Value{}, err
	}
	return node.Value(ctx, int(node.cost))
}

func (r *ApplicationAccessRead) indexedTeams(ctx context.Context, source *metadataLogicalSource) error {
	frame := applicationAccessField(source, "teams")
	index, err := directoryIndexForFrame(ctx, frame, "application-teams", func(reserve func(int64) error) (*applicationTeamIndex, error) {
		index := &applicationTeamIndex{byID: map[string][]int{}}
		err := frame.Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
			if err := reserve(768); err != nil {
				return err
			}
			team, err := applicationTeamHeader(ctx, record, func(node metadataLogicalNode) (reflect.Value, error) {
				return applicationIndexValue(ctx, node, reserve)
			})
			if err != nil {
				return err
			}
			index.byID[team.ID] = append(index.byID[team.ID], len(index.teams))
			index.teams = append(index.teams, team)
			index.idBytes += int64(len(team.ID))
			return nil
		})
		return index, err
	})
	if err != nil {
		return err
	}
	app := &r.Installation
	if !app.AllTeams && !app.AllPublicTeams {
		// Preserve directory order and duplicate records, even if the grant
		// names one ID several times or lists the teams out of order.
		var positions []int
		seen := map[string]bool{}
		for _, id := range app.TeamIDs {
			if !seen[id] {
				seen[id] = true
				positions = append(positions, index.byID[id]...)
			}
		}
		slices.Sort(positions)
		if err := r.charge(ctx, int64(len(positions))*1024); err != nil {
			return err
		}
		teams := make([]domain.Team, len(positions))
		for i, position := range positions {
			teams[i] = index.teams[position]
		}
		app.ResolveTeamAccess(teams, nil)
		return nil
	}
	var settings map[string]domain.TeamSettings
	if !app.AllTeams {
		settings, err = applicationTeamSettings(ctx, applicationAccessField(source, "teamSettings"))
		if err != nil {
			return err
		}
	}
	if err := r.charge(ctx, int64(len(index.teams))*1024+index.idBytes); err != nil {
		return err
	}
	app.ResolveTeamAccess(index.teams, settings)
	return nil
}

func applicationTeamSettings(ctx context.Context, frame metadataLogicalNode) (map[string]domain.TeamSettings, error) {
	return directoryIndexForFrame(ctx, frame, "application-settings", func(reserve func(int64) error) (map[string]domain.TeamSettings, error) {
		settings := map[string]domain.TeamSettings{}
		err := frame.MapEntries(ctx, func(key, record metadataLogicalNode) error {
			if err := reserve(2048); err != nil {
				return err
			}
			id, err := applicationIndexValue(ctx, key, reserve)
			if err != nil {
				return err
			}
			policy, err := applicationTeamPolicy(ctx, record, func(node metadataLogicalNode) (reflect.Value, error) {
				return applicationIndexValue(ctx, node, reserve)
			})
			if err == nil {
				settings[id.String()] = policy
			}
			return err
		})
		return settings, err
	})
}

// A client can have multiple registrations, even in the same workspace.
// Retain their order and materialize scopes and display fields only on hits.
func visitApplicationRegistrations(ctx context.Context, frame metadataLogicalNode, clientID string, visit func(metadataLogicalNode) error) error {
	index, err := directoryIndexForFrame(ctx, frame, "application-clients", func(reserve func(int64) error) (map[string][]metadataLogicalNode, error) {
		index := map[string][]metadataLogicalNode{}
		err := frame.Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
			client, err := applicationAccessChild(ctx, record, "ClientID")
			if err != nil {
				return err
			}
			if err := reserve(384); err != nil {
				return err
			}
			id, err := applicationIndexValue(ctx, client, reserve)
			if err != nil {
				return err
			}
			record.window = nil
			index[id.String()] = append(index[id.String()], record)
			return nil
		})
		return index, err
	})
	if errors.Is(err, errDirectoryIndexFull) {
		return frame.Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
			client, err := applicationAccessChild(ctx, record, "ClientID")
			if err != nil {
				return err
			}
			equal, err := client.StringEqual(ctx, clientID)
			if err != nil || !equal {
				return err
			}
			return visit(record)
		})
	}
	if err != nil {
		return err
	}
	for _, record := range index[clientID] {
		if err := visit(record); err != nil {
			return err
		}
	}
	return ctx.Err()
}
