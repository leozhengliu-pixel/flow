package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// A project reference needs four display fields. Reading its full body here
// would make a small issue event scale with an unrelated project's history.
func (s *SQLiteStore) realtimeReferenceRows(ctx context.Context, workspace string, ids []string, grouped bool) (issueReferences, error) {
	refs := newIssueReferences(domain.Bootstrap{})
	keys := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			keys = append(keys, id)
			seen[id] = true
		}
	}
	if len(keys) > eventSourceMaxReferences {
		return refs, ErrEventSourceBudget
	}
	function := "JSON_OBJECT"
	if s.dialect == "postgres" {
		function = "JSON_BUILD_OBJECT"
	}
	fields := []string{}
	for _, name := range []string{"id", "name", "icon", "color"} {
		fields = append(fields, "'"+name+"',"+s.jsonText("data", name))
	}
	project := function + "(" + strings.Join(fields, ",") + ")"
	if s.dialect == "postgres" {
		project = "CONVERT_TO(CAST(" + project + " AS TEXT),'UTF8')"
	}
	value := "CASE WHEN field='projects' THEN " + project + " ELSE data END"
	used := 0
	for start := 0; start < len(keys); start += 200 {
		where, args := bindList("record_key", keys[start:min(start+200, len(keys))])
		rows, err := s.db.QueryContext(ctx, `SELECT field,record_key,CASE WHEN LENGTH(`+value+`)<=16384 THEN `+value+` ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','states','users','labels','projects') AND `+where, append([]any{workspace}, args...)...)
		if err != nil {
			return refs, err
		}
		for rows.Next() {
			var field, key string
			var raw []byte
			if err := rows.Scan(&field, &key, &raw); err != nil {
				rows.Close()
				return refs, err
			}
			used += len(raw)*3 + 256
			if raw == nil || used > 1<<20 {
				rows.Close()
				return refs, ErrEventSourceBudget
			}
			err = refs.decodeReference(field, nil, func(target any) error {
				if err := json.Unmarshal(raw, target); err != nil {
					if grouped {
						return ErrEventSourceBudget // Repeat in request order for the original error.
					}
					return err
				}
				// A shared lookup must not supply another key's display value.
				if grouped {
					if id, ok := metadataRecordValueKey(reflect.ValueOf(target).Elem()); !ok || id != key {
						return ErrEventSourceBudget
					}
				}
				return nil
			})
			if err != nil {
				rows.Close()
				return refs, err
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return refs, err
		}
	}
	return refs, nil
}

func appendRealtimeReferences(ids []string, issue domain.Issue) []string {
	ids = append(ids, issue.Team.ID, issue.State.ID, issue.Creator.ID)
	for i := range issue.Attachments {
		ids = append(ids, issue.Attachments[i].Creator.ID)
	}
	if issue.Assignee != nil {
		ids = append(ids, issue.Assignee.ID)
	}
	if issue.Delegate != nil {
		ids = append(ids, issue.Delegate.ID)
	}
	if issue.Project != nil {
		ids = append(ids, issue.Project.ID)
	}
	for _, label := range issue.Labels {
		ids = append(ids, label.ID)
	}
	return ids
}

func (s *SQLiteStore) resolveRealtimeIssueReferences(ctx context.Context, workspace string, issue domain.Issue) (domain.Issue, error) {
	refs, err := s.realtimeReferenceRows(ctx, workspace, appendRealtimeReferences(nil, issue), false)
	if err != nil {
		return issue, err
	}
	issues := []domain.Issue{refs.resolve(issue)}
	if err := s.HideDeletedIssueLabels(ctx, workspace, issues); err != nil {
		return issue, err
	}
	return issues[0], nil
}

// Stage only complete groups. Even the last body must fit the original
// 1 MiB allowance after charging every preceding body twice plus 512 bytes.
// Leave the source empty for ordered point reads on any uncertain match.
func (s *SQLiteStore) readShortRealtimeIssues(ctx context.Context, source *RealtimeIssueSource, ids []string, versionSQL string) error {
	where, args := bindList("id", ids)
	limit := ((1<<20)/len(ids) - 512) / 2
	rows, err := s.db.QueryContext(ctx, `SELECT id,LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END,`+versionSQL+
		` FROM issue_records WHERE workspace_key=? AND `+where, append([]any{limit, source.workspace}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	issues := make(map[string]domain.Issue, len(ids))
	var keys []string
	versions := make(map[string]int64, len(ids))
	used := 0
	for rows.Next() {
		var id string
		var raw []byte
		var size int
		var version int64
		if err := rows.Scan(&id, &size, &raw, &version); err != nil {
			return err
		}
		if raw == nil || !slices.Contains(ids, id) {
			return nil
		}
		issue, err := unmarshalIssueRecord(raw)
		if err != nil || issue.ID != id || issue.AgentSessionID != "" {
			return nil
		}
		used += size*2 + 512
		versions[id] = version
		issues[id] = issue
		keys = appendRealtimeReferences(keys, issue)
	}
	if err := rows.Err(); err != nil || len(issues) != len(ids) {
		return err
	}
	refs, err := s.realtimeReferenceRows(ctx, source.workspace, keys, true)
	individual := errors.Is(err, ErrEventSourceBudget)
	if individual {
		refs = issueReferences{}
	} else if err != nil {
		return err
	}
	// Reuse admitted bodies even when references only fit individually.
	// Keep the label work allowance independent for every issue.
	for _, id := range ids {
		if individual {
			issues[id], err = s.resolveRealtimeIssueReferences(ctx, source.workspace, issues[id])
		} else {
			item := []domain.Issue{refs.resolve(issues[id])}
			err = s.HideDeletedIssueLabels(ctx, source.workspace, item)
			issues[id] = item[0]
		}
		if err != nil {
			return err
		}
	}
	source.issues = issues
	if source.recordVersions != nil {
		source.recordVersions = versions
	}
	source.bytes = used
	return nil
}

// ReadRealtimeDocumentComments transfers a complete bounded comment set.
// Overflow never returns a partial set that could replace a client's list.
func (s *SQLiteStore) ReadRealtimeDocumentComments(ctx context.Context, workspace, id string) ([]domain.Comment, int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT CASE WHEN SUM(LENGTH(data)+256) OVER (ORDER BY created_at,id)<=262144 THEN data ELSE NULL END FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? ORDER BY created_at,id LIMIT 4097`, workspace, id)
	if err != nil {
		return nil, 0, err
	}
	comments := []domain.Comment{}
	ids := []string{}
	used := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if raw == nil || len(comments) >= 4096 {
			rows.Close()
			return nil, 0, ErrEventSourceBudget
		}
		var item domain.Comment
		if err := json.Unmarshal(raw, &item); err != nil {
			rows.Close()
			return nil, 0, err
		}
		comments = append(comments, item)
		ids = append(ids, item.User.ID)
		used += len(raw)*3 + 256
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	refs, err := s.realtimeReferenceRows(ctx, workspace, ids, false)
	if err != nil {
		return nil, 0, err
	}
	for i := range comments {
		if user, ok := refs.users[comments[i].User.ID]; ok {
			comments[i].User = user
		}
	}
	return comments, used, nil
}

func (s *SQLiteStore) ReadRealtimeProjectTeams(ctx context.Context, workspace string, ids []string) (map[string][]string, int, error) {
	result := map[string][]string{}
	keys := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			keys = append(keys, id)
			seen[id] = true
		}
	}
	if len(keys) > eventSourceMaxReferences {
		return nil, 0, ErrEventSourceBudget
	}
	used := 0
	for start := 0; start < len(keys); start += 200 {
		where, args := bindList("record_key", keys[start:min(start+200, len(keys))])
		value := s.jsonText("data", "teamIds")
		rows, err := s.db.QueryContext(ctx, `SELECT record_key,LENGTH(`+value+`),CASE WHEN LENGTH(`+value+`)<=32768 THEN `+value+` ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+where, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var id string
			var raw []byte
			var size sql.NullInt64
			if err := rows.Scan(&id, &size, &raw); err != nil {
				rows.Close()
				return nil, 0, err
			}
			if size.Valid && size.Int64 > 32768 {
				rows.Close()
				return nil, 0, ErrEventSourceBudget
			}
			used += len(raw)*3 + len(id) + 128
			if used > 1<<20 {
				rows.Close()
				return nil, 0, ErrEventSourceBudget
			}
			var teams []string
			if raw != nil {
				if err := json.Unmarshal(raw, &teams); err != nil {
					rows.Close()
					return nil, 0, err
				}
			}
			result[id] = teams
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	return result, used, nil
}

func (s *SQLiteStore) RealtimeMetadataVersion(ctx context.Context, workspace string, key RecordKey) (string, error) {
	if s.RecordJournalReady() {
		version, deleted, err := s.RecordVersion(ctx, workspace, key)
		if deleted {
			version = ""
		}
		return version, err
	}
	var version string
	err := s.db.QueryRowContext(ctx, `SELECT version FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?`, workspace, key.Kind, key.ID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return version, err
}

// JournalProjectProof reads one small canonical row and its committed version
// in one snapshot. A missing proof invalidates the delta. In particular, never
// stream or fingerprint a large body just to reject its abbreviated form.
func (s *SQLiteStore) JournalProjectProof(ctx context.Context, workspace string, record RecordDelta) ([]byte, error) {
	key := record.Key
	if workspace == "" || key.Kind != "projects" || !validMetadataKey(key) || key.ID == "" || record.Version == "" || record.Deleted || !s.RecordJournalReady() {
		return nil, nil
	}
	if s.metadataResidency != nil {
		admitted, release, err := s.admitMetadataWork(ctx, 2<<20)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = admitted
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var raw []byte
	query := "SELECT CASE WHEN " + metadataByteLength(s.dialect, "data") + "<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?"
	err = tx.QueryRowContext(ctx, query, MetadataRecordPageMaxBytes-metadataPageOverhead-1024, workspace, key.Kind, key.ID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || raw == nil {
		return nil, err
	}
	item := MetadataRecord{Key: key}
	if err := s.committedMetadataRecordVersion(ctx, tx, workspace, &item); err != nil {
		return nil, err
	}
	if item.Version != record.Version {
		return nil, nil
	}
	return raw, nil
}
