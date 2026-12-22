package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

// The display directory can change without touching the project or its
// authorization epoch. Only live frame proofs carry this extra fence. Never
// use it as a record version in the journal or durable replay.
func projectEventFence(version string) (string, int64, bool) {
	root, raw, linked := strings.Cut(version, "@users=")
	if !linked {
		return version, 0, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return root, n, err == nil && n > 0 && strconv.FormatInt(n, 10) == raw && root != ""
}

func compactEventHeader(ctx context.Context, raw []byte, id string, phase int) (*projectSplitCompactIndex, error) {
	part := legacySessionJSONPart{input: bytes.NewReader(raw), size: int64(len(raw))}
	return projectSplitCompactHeader(ctx, part, id, phase)
}

// The caller read the physical row and its version in tx. Use those same
// bytes instead of spooling the parent a second time. Never publish a prefix.
func (s *SQLiteStore) expandEventProject(ctx context.Context, tx *sqlTx, workspace, id string, raw []byte, phase int, capture bool) ([]byte, int64, error) {
	if phase < projectSplitEmbedded || phase > projectSplitComplete {
		return nil, 0, errProjectSplitMismatch
	}
	if phase < projectSplitCompact {
		return raw, 0, nil
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return nil, 0, err
	}
	index, err := compactEventHeader(ctx, raw, id, phase)
	if err != nil {
		return nil, 0, err
	}
	if tx.dialect == "sqlite" {
		if err := rejectCompactProjectAliases(ctx, tx, workspace, id); err != nil {
			return nil, 0, err
		}
	}
	if !index.compact {
		return raw, 0, nil
	}
	var users int64
	if d := index.display; d != nil && (d.leadID != "" || d.creator) {
		if !capture {
			return nil, 0, nil
		}
		users, err = displayDirectoryVersion(ctx, tx, workspace, "")
		if err != nil || users <= 0 {
			return nil, 0, err
		}
	}
	out := projectRecordSink{limit: ProjectEventProofBytes}
	writer := projectSplitCompactWriter{ctx: ctx, out: &out}
	// readProjectEventProof pins metadataReadOptions until expansion ends.
	if err := writer.expandSnapshot(index, owner, tx, workspace, id); err != nil {
		if errors.Is(err, errProjectRecordFull) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	return out.data.Bytes(), users, ctx.Err()
}

// Dependency visibility only uses ID and teamIds. Validate the compact
// header, including duplicate keys and team identities, without materializing
// comments, histories or display users that the projection cannot read.
func (s *SQLiteStore) projectEventTeams(ctx context.Context, owner *ResourceRead, raw []byte, id string, phase int) (domain.Project, bool, error) {
	if phase >= projectSplitCompact {
		scratch, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 128<<10)
		if err != nil {
			return domain.Project{}, false, err
		}
		defer release()
		index, err := compactEventHeader(scratch, raw, id, phase)
		if err != nil {
			return domain.Project{}, false, err
		}
		if index.compact {
			p := index.fields["teamIds"]
			teams := raw[p.start : p.start+p.size]
			item := domain.Project{ID: id}
			cost, err := metadataAggregatePayloadJSONWork(ctx, teams)
			if err != nil {
				return domain.Project{}, false, err
			}
			if cost > 2<<20 {
				return domain.Project{}, false, nil
			}
			if err := owner.reserve(ctx, cost+1); err != nil {
				return domain.Project{}, false, err
			}
			if err := json.Unmarshal(teams, &item.TeamIDs); err != nil {
				return domain.Project{}, false, err
			}
			return item, true, nil
		}
	}
	var item domain.Project
	ok, err := s.decodeProjectEvent(ctx, raw, id, &item)
	return domain.Project{ID: item.ID, TeamIDs: item.TeamIDs}, ok, err
}
