package main

import (
	"fmt"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) documentSubscriberIDs(data *domain.Bootstrap, requested, kept []string) ([]string, error) {
	ids := make([]string, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	existing := make(map[string]bool, len(kept))
	for _, id := range kept {
		existing[id] = true
	}
	var added, invalid []string
	for _, id := range requested {
		id = strings.TrimSpace(id)
		if seen[id] {
			continue
		}
		seen[id] = true
		if id == "" {
			invalid = append(invalid, id)
			continue
		}
		ids = append(ids, id)
		if !existing[id] {
			added = append(added, id)
		}
	}
	if len(added) > 0 {
		if s.authDisabled {
			for _, id := range added {
				if userByID(data, id) == nil || formerMember(data, id) {
					invalid = append(invalid, id)
				}
			}
		} else {
			if data.ActiveDocumentSubscribers == nil {
				return nil, store.ErrBoundedMetadataCoverage
			}
			active, err := data.ActiveDocumentSubscribers(added)
			if err != nil {
				return nil, err
			}
			for _, id := range added {
				if !active[id] {
					invalid = append(invalid, id)
				}
			}
		}
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("%w: unknown or inactive document subscriber IDs %q", errInvalid, invalid)
	}
	return ids, nil
}
