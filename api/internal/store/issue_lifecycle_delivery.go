package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type issueDeliveryKey struct{}

// IssueDeliveryContext selects durable routing inputs for callbacks which
// may run before the local journal consumer has installed the write.
func IssueDeliveryContext(ctx context.Context, event string) context.Context {
	if strings.HasPrefix(event, "issue.") || event == "trash.restored" {
		return context.WithValue(ctx, issueDeliveryKey{}, true)
	}
	return ctx
}

func (s *SQLiteStore) issueDelivery(ctx context.Context, workspace string) bool {
	durable, _ := ctx.Value(issueDeliveryKey{}).(bool)
	return durable && workspace != "" && s.RecordJournalReady()
}

func (s *SQLiteStore) issueDeliverySource(ctx context.Context, workspace string, fields ...string) (*metadataLogicalSource, bool, error) {
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, false, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	fields = append(fields, "workspace", "viewer", "viewerRole")
	if err := s.issueLifecycleSource(parser, owner, tx, workspace, stamp, fields); err != nil {
		return nil, false, err
	}
	source := owner.source
	owner.source = nil
	return source, true, nil
}
