package store

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

const scrubFixedWork = 2 << 20
const scrubHeaderKeys = 8 << 10
const scrubRecordWork = metadataWorkBytesDefault - scrubFixedWork

type scrubHeader struct {
	keys      []string
	size      int64
	aggregate string
}

type scrubReader struct {
	ctx    context.Context
	tx     *sqlTx
	target int
	column string
	scope  any
	header scrubHeader
}

type scrubReadError struct{ error }

func (e *scrubReadError) Unwrap() error { return e.error }

func (r *scrubReader) ReadAt(p []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if offset < 0 {
		return 0, ErrMetadataRecordQuery
	}
	if len(p) == 0 {
		return 0, nil
	}
	if offset >= r.header.size {
		return 0, io.EOF
	}
	target := personScrubTargets[r.target]
	column := r.column
	switch r.tx.dialect {
	case "sqlite":
		column = "CAST(" + column + " AS BLOB)"
	case "mysql":
		column = "CAST(" + column + " AS BINARY)"
	case "postgres":
		if personTextColumns[column] {
			column = "convert_to(" + column + ",'UTF8')"
		}
	}
	where := target.scope + "=?"
	for _, key := range target.keys {
		where += " AND " + key + "=?"
	}
	n := 0
	for n < len(p) && offset+int64(n) < r.header.size {
		size := min(int64(metadataRecordChunkBytes), int64(len(p)-n), r.header.size-offset-int64(n))
		args := []any{offset + int64(n) + 1, size, r.scope}
		for _, key := range r.header.keys {
			args = append(args, key)
		}
		var chunk []byte
		if err := r.tx.QueryRowContext(r.ctx, "SELECT SUBSTR("+column+",?,?) FROM "+target.table+" WHERE "+where, args...).Scan(&chunk); err != nil {
			return n, &scrubReadError{err}
		}
		if int64(len(chunk)) != size {
			return n, &scrubReadError{io.ErrUnexpectedEOF}
		}
		n += copy(p[n:], chunk)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func scrubByteLength(dialect, column string) string {
	if dialect == "sqlite" {
		return "LENGTH(CAST(" + column + " AS BLOB))"
	}
	if dialect == "postgres" {
		return "OCTET_LENGTH(" + column + ")"
	}
	return "LENGTH(" + column + ")"
}

// A candidate row is locked before its first chunk is read.
// No rewritten body outlives its one-record allowance.
func (s *SQLiteStore) scrubPersonCopiesBounded(ctx context.Context, workspaceKey, workspaceID string, anonymous domain.User) (int, error) {
	ctx, release, err := s.admitMetadataWork(ctx, scrubFixedWork)
	if err != nil {
		return 0, err
	}
	defer release()
	for attempt := 0; ; attempt++ {
		count, err := s.scrubPersonAttempt(ctx, workspaceKey, workspaceID, anonymous)
		if !errors.Is(err, errScrubLockConflict) || attempt == fullMutationAttempts-1 || ctx.Err() != nil {
			return count, err
		}
		if err := concurrentWriteBackoff(ctx, attempt+1); err != nil {
			return 0, err
		}
	}
}

func (s *SQLiteStore) scrubPersonAttempt(ctx context.Context, workspaceKey, workspaceID string, anonymous domain.User) (count int, err error) {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = tx.Rollback()
		// A page can report a lock conflict on iteration as well as at
		// query time. Never replay an ambiguous commit.
		if err != nil && !tx.commitStarted {
			err = scrubConflict(err)
		}
	}()
	if err := lockScrubWorkspace(ctx, tx, workspaceKey, workspaceID); err != nil {
		return 0, err
	}
	directory := newScrubDirectory(anonymous)
	changed := 0
	for index, target := range personScrubTargets {
		scope := any(workspaceKey)
		if target.byID {
			scope = workspaceID
		}
		for _, column := range target.columns {
			last, started := []string(nil), false
			for {
				page, err := s.scrubHeaders(ctx, tx, index, column, scope, anonymous.ID, last, started)
				if err != nil {
					return 0, err
				}
				for _, header := range page {
					if tx.dialect == "mysql" && len(target.keys) != 0 {
						found, err := lockScrubRow(ctx, tx, index, column, scope, &header)
						if err != nil {
							return 0, err
						}
						if !found {
							continue
						}
					}
					reader := &scrubReader{ctx: ctx, tx: tx, target: index, column: column, scope: scope, header: header}
					part, cost, valid, err := scrubPreflight(ctx, reader, header.size)
					if err != nil {
						return 0, err
					}
					if !valid {
						continue
					}
					_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, cost)
					if err != nil {
						return 0, err
					}
					rewritten, err := func() (bool, error) {
						defer release()
						raw := make([]byte, int(part.size))
						if _, err := io.ReadFull(io.NewSectionReader(reader, part.offset, part.size), raw); err != nil {
							return false, err
						}
						apply := directory.forRow(target.table, header.keys)
						next, changed := scrubPersonJSON(raw, anonymous, target.table == "domain_events" && header.aggregate == anonymous.ID, apply)
						if !changed {
							return false, nil
						}
						value := any(next)
						if personTextColumns[column] {
							value = string(next)
						}
						args := []any{value, scope}
						for _, key := range header.keys {
							args = append(args, key)
						}
						result, err := tx.ExecContext(ctx, target.updates[column], args...)
						if err != nil {
							return false, err
						}
						if n, err := result.RowsAffected(); err != nil {
							return false, err
						} else if n != 1 {
							return false, ErrConcurrentWrite
						}
						return true, nil
					}()
					if err != nil {
						return 0, err
					}
					if rewritten {
						changed++
					}
				}
				if len(page) == 0 || len(target.keys) == 0 {
					break
				}
				last, started = page[len(page)-1].keys, true
			}
		}
	}
	if changed == 0 {
		return 0, nil
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	slog.Info("scrubbed stored copies of an erased person", "workspace", workspaceKey, "values", changed)
	return changed, nil
}

func (s *SQLiteStore) scrubHeaders(ctx context.Context, tx *sqlTx, index int, column string, scope any, person string, last []string, started bool) ([]scrubHeader, error) {
	target := personScrubTargets[index]
	selected := make([]string, 0, len(target.keys)*2+3)
	for _, key := range target.keys {
		length := scrubByteLength(s.dialect, key)
		selected = append(selected, length, fmt.Sprintf("CASE WHEN %s<=%d THEN %s ELSE NULL END", length, scrubHeaderKeys, key))
	}
	selected = append(selected, scrubByteLength(s.dialect, column))
	where := target.scope + "=? AND " + s.textCast(column) + " LIKE ? ESCAPE '!'"
	args := []any{scope, labelReferencePattern(person)}
	if target.table == "domain_events" {
		length := scrubByteLength(s.dialect, "aggregate_id")
		selected = append(selected, length, fmt.Sprintf("CASE WHEN %s<=%d THEN aggregate_id ELSE NULL END", length, scrubHeaderKeys))
		where = target.scope + "=? AND " + column + " IS NOT NULL AND (aggregate_id=? OR " + s.textCast(column) + " LIKE ? ESCAPE '!')"
		args = []any{scope, person, labelReferencePattern(person)}
	}
	if started {
		var terms []string
		for i, key := range target.keys {
			term := ""
			for j := 0; j < i; j++ {
				term += target.keys[j] + "=? AND "
				args = append(args, last[j])
			}
			terms = append(terms, "("+term+key+">?)")
			args = append(args, last[i])
		}
		where += " AND (" + strings.Join(terms, " OR ") + ")"
	}
	order := ""
	if len(target.keys) != 0 {
		order = " ORDER BY " + strings.Join(target.keys, ",")
	}
	// MySQL would lock every row it scans, also those that do not name the
	// person, and fail on any edit in progress. lockScrubRow follows there.
	lock := ""
	if tx.dialect == "postgres" {
		lock = " FOR UPDATE NOWAIT"
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(selected, ",")+" FROM "+target.table+" WHERE "+where+order+" LIMIT 50"+lock, args...)
	if err != nil {
		return nil, fmt.Errorf("scan %s.%s: %w", target.table, column, err)
	}
	defer rows.Close()
	page := make([]scrubHeader, 0, 50)
	for rows.Next() {
		lengths, keys := make([]int64, len(target.keys)), make([]sql.NullString, len(target.keys))
		var aggregateSize int64
		var aggregate sql.NullString
		item := scrubHeader{keys: make([]string, len(target.keys))}
		dest := make([]any, 0, len(target.keys)*2+3)
		for i := range keys {
			dest = append(dest, &lengths[i], &keys[i])
		}
		dest = append(dest, &item.size)
		if target.table == "domain_events" {
			dest = append(dest, &aggregateSize, &aggregate)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, key := range keys {
			if lengths[i] < 0 || lengths[i] > scrubHeaderKeys || !key.Valid {
				return nil, fmt.Errorf("%w: personal scrub key exceeds header allowance", ErrMetadataWorkBudget)
			}
			item.keys[i] = key.String
		}
		if target.table == "domain_events" {
			if aggregateSize < 0 || aggregateSize > scrubHeaderKeys || !aggregate.Valid {
				return nil, fmt.Errorf("%w: personal scrub aggregate exceeds header allowance", ErrMetadataWorkBudget)
			}
			item.aggregate = aggregate.String
		}
		if item.size < 0 {
			return nil, ErrMetadataRecordQuery
		}
		page = append(page, item)
	}
	return page, rows.Err()
}

// lockScrubRow locks one row found by a scan without locks and takes its size
// again: the row can have changed or gone since.
func lockScrubRow(ctx context.Context, tx *sqlTx, index int, column string, scope any, header *scrubHeader) (bool, error) {
	target := personScrubTargets[index]
	where, args := target.scope+"=?", []any{scope}
	for i, key := range target.keys {
		where += " AND " + key + "=?"
		args = append(args, header.keys[i])
	}
	var size sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT "+scrubByteLength(tx.dialect, column)+" FROM "+target.table+" FORCE INDEX (PRIMARY) WHERE "+where+" FOR UPDATE NOWAIT", args...).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock %s.%s: %w", target.table, column, err)
	}
	header.size = size.Int64
	return size.Valid, nil
}

// Generic JSON admission charges decoder/raw storage, structural containers,
// encoder growth, returned output, NUL stripping and text/SQL copies. It
// preserves Decoder's first-value behavior: trailing bytes are not validated,
// and an invalid first value remains unchanged rather than aborting the job.
func scrubPreflight(ctx context.Context, input io.ReaderAt, size int64) (metadataCollectionRange, int, bool, error) {
	scanner := metadataCollectionScanner{ctx: ctx, input: bufio.NewReaderSize(io.NewSectionReader(input, 0, size), metadataRecordChunkBytes)}
	part, err := scanner.value(0)
	if err != nil {
		if ctx.Err() != nil {
			return part, 0, false, ctx.Err()
		}
		var readError *scrubReadError
		if errors.As(err, &readError) {
			return part, 0, false, err
		}
		if errors.Is(err, errMetadataCollectionJSON) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return part, 0, false, nil
		}
		return part, 0, false, err
	}
	var first [1]byte
	if _, err := input.ReadAt(first[:], part.offset); err != nil {
		return part, 0, false, err
	}
	if first[0] != '{' && first[0] != '[' {
		return part, 0, false, nil
	}
	cost, encoded := int64(256<<10), part.size
	add := func(value int64) error {
		if value < 0 || value > int64(scrubRecordWork)-cost {
			return ErrMetadataWorkBudget
		}
		cost += value
		return nil
	}
	if part.size > int64(scrubRecordWork)/4 {
		return part, 0, false, ErrMetadataWorkBudget
	}
	if err := add(part.size * 4); err != nil {
		return part, 0, false, err
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(input, part.offset, part.size), metadataRecordChunkBytes)
	quoted, escaped := false, false
	for {
		if err := ctx.Err(); err != nil {
			return part, 0, false, err
		}
		char, width, err := reader.ReadRune()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return part, 0, false, err
		}
		if !quoted {
			switch char {
			case '"':
				quoted = true
				err = add(128)
			case '{', '[':
				err = add(1024)
			case ':', ',':
				err = add(128)
			}
			if err != nil {
				return part, 0, false, err
			}
			continue
		}
		if escaped {
			escaped = false
			continue
		}
		switch char {
		case '\\':
			escaped = true
		case '"':
			quoted = false
		case '<', '>', '&':
			encoded += 5
		case '\u2028', '\u2029':
			encoded += 3
		case utf8.RuneError:
			if width == 1 {
				encoded += 2
			}
		}
		if encoded > int64(scrubRecordWork)/6 {
			return part, 0, false, ErrMetadataWorkBudget
		}
	}
	if encoded > int64(scrubRecordWork)/6 {
		return part, 0, false, ErrMetadataWorkBudget
	}
	if err := add(encoded * 6); err != nil {
		return part, 0, false, err
	}
	return part, int(cost), true, nil
}

var errScrubLockConflict = errors.New("personal scrub lock contention")

func scrubConflict(err error) error {
	if databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" || databaseDeadlock(err) || sqliteBusy(err) {
		return errors.Join(ErrConcurrentWrite, errScrubLockConflict, err)
	}
	return err
}

func lockScrubWorkspace(ctx context.Context, tx *sqlTx, workspace, id string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE NOWAIT"
	}
	var key, stable string
	err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+lock, workspace).Scan(&key, &stable)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	if key != workspace || stable != id || !validProjectWorkspace(id) {
		return ErrConcurrentWrite
	}
	return nil
}

// ID-only project roles must resolve to exactly DeletedUserIdentity, even
// on a second pass over a historical scrub that kept e.g. active or app
// fields. Normalize only the matching directory entries. Embedded copies
// elsewhere still follow the general personal-data scrub rules.
type scrubDirectory map[string]any

func newScrubDirectory(user domain.User) scrubDirectory {
	return scrubDirectory{
		"id": user.ID, "name": user.Name, "displayName": user.DisplayName,
		"email": "", "active": false, "emailVerified": false, "deleted": true,
	}
}

func (d scrubDirectory) forRow(table string, keys []string) func(any) bool {
	switch {
	case table == "workspace_metadata_records" && len(keys) == 2 && keys[0] == "users" && keys[1] == d["id"]:
		return d.entry
	case table == "workspace_states":
		return d.inline
	}
	return nil
}

func (d scrubDirectory) inline(value any) bool {
	root, _ := value.(map[string]any)
	users, _ := root["users"].([]any)
	changed := false
	for _, u := range users {
		if d.entry(u) {
			changed = true
		}
	}
	return changed
}

func (d scrubDirectory) entry(value any) bool {
	u, _ := value.(map[string]any)
	if u["id"] != d["id"] || maps.Equal(u, d) {
		return false
	}
	clear(u)
	maps.Copy(u, d)
	return true
}
