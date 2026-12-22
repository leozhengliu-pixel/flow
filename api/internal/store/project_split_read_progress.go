package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"slices"

	"flow/api/internal/domain"
)

// The caller owns the authorized parent snapshot, the original 2 MiB
// progress parser/page reservation and the final live authority check.
// A missing or ambiguous mirror must never select embedded history.
func (r *ResourceRead) readProjectSplitWindow(ctx context.Context, tx *sqlTx, workspace, id string, page *progressWindowPage) error {
	return r.readProjectSplitMaskedWindow(ctx, tx, workspace, id, page, allProjectProgressFields)
}

const allProjectProgressFields uint8 = 1<<6 - 1

func (r *ResourceRead) readProjectSplitMaskedWindow(ctx context.Context, tx *sqlTx, workspace, id string, page *progressWindowPage, mask uint8) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.closed || r.store == nil || tx == nil || tx.database != r.store.db ||
		!validProjectChildID(workspace) || !validProjectChildID(id) || page == nil ||
		page.window.Limit < 1 || page.window.Limit > ProjectProgressMaxPage || !page.window.To.IsZero() && page.window.To.Before(page.window.From) {
		return errProjectSplitProgress
	}
	if snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snap.database != nil &&
		(snap.database != tx.database || snap.reader != tx || snap.workspace != workspace) {
		return ErrResourceAccessChanged
	}
	where, args := projectSplitProgressFilter(tx, workspace, id)
	from := " FROM workspace_content_records WHERE " + where
	scope, keys := projectChildRowFilter(tx.dialect, workspace, projectProgressKind, id, nil)
	columns := projectSplitProgressColumns(tx.dialect)
	data := "data"
	if tx.dialect == "sqlite" {
		// Count old BLOB aliases as extra rows. The actual lookup uses
		// the exact text key, including the project-specific singleton ID.
		scope = "workspace_key IN (?,?) AND kind IN (?,?) AND resource_id IN (?,?)"
		keys = []any{workspace, []byte(workspace), projectProgressKind, []byte(projectProgressKind), id, []byte(id)}
		data = "CAST(data AS BLOB)"
	}
	length := r.byteLength("data")
	query := "SELECT " + length + ",CASE WHEN " + length + "<=? THEN data END" + from + " AND " + columns +
		" AND (SELECT COUNT(*) FROM (SELECT 1 FROM workspace_content_records WHERE " + scope + " LIMIT 2) AS progress_rows)=1"
	bind := append([]any{MetadataRecordPageMaxBytes}, args...)
	var size int64
	var raw []byte
	err := tx.QueryRowContext(ctx, query, append(bind, keys...)...).Scan(&size, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return errProjectSplitProgress
	}
	if err != nil {
		return err
	}
	if size < 1 {
		return errProjectSplitProgress
	}
	if size > 64<<20 {
		return ErrMetadataWorkBudget
	}
	var input io.ReaderAt
	if size <= MetadataRecordPageMaxBytes {
		if int64(len(raw)) != size {
			return errProjectSplitProgress
		}
		input = bytes.NewReader(raw)
	} else {
		spool, err := newMetadataLogicalRecordSpool(r.store.metadataLogicalScratchContext(ctx, workspace))
		if err != nil {
			return err
		}
		defer spool.Close()
		if err := spool.checkAppend(size); err != nil {
			return err
		}
		if err := r.copyProjectSplitWindow(ctx, tx, "SELECT SUBSTR("+data+",?,?)"+from, args, size, spool); err != nil {
			return err
		}
		// Small per-point reads share the scanner's file window.
		input = &metadataGenericJSONWindow{input: spool}
	}
	// A failed expansion or cancellation must not expose a partial page.
	next := newProgressWindowPage(page.window)
	if err := next.readSplitProgressJSON(ctx, input, size, id, mask); err != nil {
		return errors.Join(errProjectSplitProgress, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	*page = *next
	return nil
}

func (r *ResourceRead) copyProjectSplitWindow(ctx context.Context, tx *sqlTx, query string, args []any, size int64, spool *RecordSpool) error {
	// The canonical adaptive fetch size is monotone. Charge the maximum
	// driver and scan copies only while transferring the row.
	release, err := r.retain(ctx, uint64(canonicalMetadataReadBytes(size))*3)
	if err != nil {
		return err
	}
	defer release()
	for offset := int64(0); offset < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(canonicalMetadataReadBytes(offset), size-offset)
		var chunk []byte
		err := tx.QueryRowContext(ctx, query, append([]any{offset + 1, n}, args...)...).Scan(&chunk)
		if errors.Is(err, sql.ErrNoRows) {
			return errProjectSplitProgress
		}
		if err != nil {
			return err
		}
		if int64(len(chunk)) != n {
			return errProjectSplitProgress
		}
		if _, err := spool.Write(chunk); err != nil {
			return err
		}
		offset += n
	}
	return nil
}

// readJSON also serves embedded projects and intentionally skips unknown
// fields and compacted series. Here the closed schema requires a complete
// mirror. Collect only five ranges and validate each point once, feeding
// the original window and expansion logic directly from that decode.
func (p *progressWindowPage) readSplitProgressJSON(ctx context.Context, input io.ReaderAt, size int64, id string, mask uint8) error {
	scanner := progressRecordScanner(ctx, input, metadataCollectionRange{size: size})
	var ranges [len(projectProgressJSONFields)]metadataCollectionRange
	var compact *bool
	var rowID, projectID bool
	err := scanner.object(func(key, value metadataCollectionRange) error {
		var name string
		if key.size > 256 || decodeProgressJSONPart(input, key, &name) != nil {
			return errProjectSplitProgress
		}
		switch name {
		case "id", "projectId":
			expected, seen := id, &projectID
			if name == "id" {
				expected, seen = projectProgressRowID(id), &rowID
			}
			// Compare encoded bytes too. Invalid UTF-8 must never become a
			// match for an ID containing the replacement character.
			wire, err := json.Marshal(expected)
			if err != nil || *seen || value.size != int64(len(wire)) {
				return errProjectSplitProgress
			}
			actual := make([]byte, len(wire))
			if _, err := input.ReadAt(actual, value.offset); err != nil {
				return err
			}
			if !bytes.Equal(actual, wire) {
				return errProjectSplitProgress
			}
			*seen = true
		case "_flowProgressCompact":
			if compact != nil || decodeProgressJSONPart(input, value, &compact) != nil || compact == nil {
				return errProjectSplitProgress
			}
		default:
			i := slices.Index(projectProgressJSONFields[:], name)
			if i < 0 || ranges[i].size != 0 {
				return errProjectSplitProgress
			}
			ranges[i] = value
		}
		return nil
	}, 0)
	if err != nil {
		return err
	}
	if err := scanner.end(); err != nil {
		return err
	}
	if !rowID || !projectID || compact == nil || *compact && mask&(1<<5) == 0 {
		return errProjectSplitProgress
	}

	var buf [4096]byte
	var points []domain.ProjectProgressHistoryPoint
	for i, part := range ranges {
		if part.size == 0 {
			return errProjectSplitProgress
		}
		series := progressRecordScanner(ctx, input, part)
		first, err := series.peek()
		if err != nil {
			return err
		}
		// Already verified as a complete JSON literal.
		if first == 'n' {
			continue
		}
		// An omitted field can only encode null. Even an empty array
		// would change the wire shape of the reconstructed project.
		if mask&(1<<i) == 0 {
			return errProjectSplitProgress
		}
		if err := series.array(func(item metadataCollectionRange) error {
			if item.size > int64(len(buf)) {
				return errProjectSplitProgress
			}
			raw := buf[:item.size]
			if _, err := input.ReadAt(raw, item.offset); err != nil {
				return err
			}
			var point domain.ProjectProgressHistoryPoint
			if err := json.Unmarshal(raw, &point); err != nil {
				return err
			}
			encoded, err := json.Marshal(point)
			if err != nil || !bytes.Equal(raw, encoded) {
				return errProjectSplitProgress
			}
			if !*compact {
				p.append(i, point)
			} else if i == len(ranges)-1 {
				if len(points) == maxCompactProgressPoints {
					return errProjectSplitProgress
				}
				points = append(points, point)
			}
			return nil
		}, 0); err != nil {
			return err
		}
	}
	if *compact {
		return p.expand(points)
	}
	return ctx.Err()
}
