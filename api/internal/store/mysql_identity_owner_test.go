package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// The delivery-owner predicate is shared by reads on several different
// indexes. Keep the b92134246 statement and its argument order per caller.
func (f identityPlanFixture) identityOwnerProbes(s, bounded *SQLiteStore) []identityProbe {
	w := f.key
	var probes []identityProbe
	add := func(name, match, old string, run func(context.Context) error) {
		probes = append(probes, identityProbe{name: name, match: match, run: func(ctx context.Context) error {
			err := run(WithDeliveryWorkspace(ctx, f.id))
			// A miss drives identifier and alias fallback, as well as empty queues.
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}, main: func(args []any) identitySQL {
			// Completion reads the key from the delivery, so only the owner ID is extra.
			end := strings.Count(old, "?")
			if strings.HasSuffix(old, "LIMIT ?") {
				return identitySQL{old, append(append([]any(nil), args[:end-1]...), args[len(args)-1])}
			}
			return identitySQL{old, args[:end]}
		}})
	}
	add("installations", "SELECT data FROM application_installations", "SELECT data FROM application_installations WHERE workspace_key=? ORDER BY id", func(ctx context.Context) error {
		_, err := s.listApplicationInstallations(ctx, w)
		return err
	})
	apps := func(ctx context.Context) error {
		read, err := bounded.beginApplicationListRead(ctx, w, nil)
		read.Close()
		return err
	}
	add("installation-size", "SUM(OCTET_LENGTH(user_id))", "SELECT COUNT(*),COALESCE(SUM(OCTET_LENGTH(user_id)),0) FROM application_installations WHERE workspace_key=?", apps)
	add("installation-users", "SELECT user_id FROM application_installations", "SELECT user_id FROM application_installations WHERE workspace_key=? ORDER BY id", apps)
	add("comment", "SELECT data FROM workspace_content_records", "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?", func(ctx context.Context) error {
		_, err := s.ResourceComment(ctx, w, "project_one", "comment")
		return err
	})
	add("notification", "SELECT data FROM workspace_content_records", "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=? AND owner_id=?", func(ctx context.Context) error {
		_, err := s.NotificationRecord(ctx, w, f.user, "notice")
		return err
	})
	notifications := func(ctx context.Context) error {
		_, err := s.QueryNotifications(ctx, NotificationQuery{Workspace: w, UserID: f.user, IncludeSnoozed: true, IncludeArchived: true, IncludeDeleted: true})
		return err
	}
	add("unread", "SELECT COUNT(*) FROM workspace_content_records n", `SELECT COUNT(*) FROM workspace_content_records n WHERE n.workspace_key=? AND n.kind='notification' AND n.owner_id=? AND COALESCE(CAST(JSON_EXTRACT(CONVERT(n.data USING utf8mb4), '$.readAt') AS CHAR),'') NOT LIKE '%"%'`, notifications)
	add("inbox", "SELECT n.data,n.created_at,n.id", `SELECT n.data,n.created_at,n.id FROM workspace_content_records n WHERE n.workspace_key=? AND n.kind='notification' AND n.owner_id=? ORDER BY n.created_at DESC,n.id DESC LIMIT ?`, notifications)
	add("references", "SELECT field,data FROM workspace_metadata_records", `SELECT field,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','states','users','labels','projects') AND record_key IN (?)`, notifications)
	add("labels", "SELECT label_id FROM issue_label_tombstones", "SELECT label_id FROM issue_label_tombstones WHERE workspace_key=? AND label_id IN (?)", func(ctx context.Context) error {
		owner := &ResourceRead{store: s}
		defer owner.Close()
		_, err := readIssueLabelTombstones(ctx, s.db, w, []string{"label"}, owner, "")
		return err
	})
	issue := func(ctx context.Context) error { _, err := s.IssueRecord(ctx, w, "missing"); return err }
	add("issue-id", "issue_records WHERE workspace_key=? AND id=?", "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", issue)
	add("issue-identifier", "issue_records WHERE workspace_key=? AND identifier=?", "SELECT data FROM issue_records WHERE workspace_key=? AND identifier=?", issue)
	add("issue-alias", "FROM issue_identifier_aliases", "SELECT i.data FROM issue_identifier_aliases a JOIN issue_records i ON i.workspace_key=a.workspace_key AND i.id=a.issue_id WHERE a.workspace_key=? AND a.identifier=? LIMIT 1", issue)
	hook := func(ctx context.Context) error { _, err := s.WebhookDeliveryIssueTeam(ctx, w, "missing"); return err }
	add("hook-issue", "issue_records WHERE workspace_key=? AND id=?", "SELECT team_id FROM issue_records WHERE workspace_key=? AND id=?", hook)
	add("hook-identifier", "issue_records WHERE workspace_key=? AND identifier=?", "SELECT team_id FROM issue_records WHERE workspace_key=? AND identifier=?", hook)
	add("hook-alias", "FROM issue_identifier_aliases", `SELECT i.team_id FROM issue_identifier_aliases a
			JOIN issue_records i ON i.workspace_key=a.workspace_key AND i.id=a.issue_id
			WHERE a.workspace_key=? AND a.identifier=? LIMIT 1`, hook)
	add("hook-comment", "SELECT resource_id FROM workspace_content_records", "SELECT resource_id FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND id=?", func(ctx context.Context) error {
		_, err := s.WebhookDeliveryCommentParent(ctx, w, "comment")
		return err
	})
	add("hook-team", "FROM workspace_metadata_records t LEFT JOIN", `SELECT NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(t.data USING utf8mb4), '$.private')), 'null'),NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(p.data USING utf8mb4), '$.access')), 'null'),NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(p.data USING utf8mb4), '$.parentTeamId')), 'null')
		FROM workspace_metadata_records t LEFT JOIN workspace_metadata_records p
		ON p.workspace_key=t.workspace_key AND p.field='teamSettings' AND p.record_key=t.record_key
		WHERE t.workspace_key=? AND t.field='teams' AND t.record_key=CAST(? AS BINARY)`, func(ctx context.Context) error {
		_, err := s.WebhookTeamsArePublic(ctx, w, []string{"team"})
		return err
	})
	add("hook-scope", "FROM workspace_metadata_records", `SELECT NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4), '$.teamIds')), 'null') FROM workspace_metadata_records
		WHERE workspace_key=? AND field=? AND record_key=CAST(? AS BINARY)`, func(ctx context.Context) error {
		_, err := s.WebhookDeliveryScopeFields(ctx, w, RecordKey{"projects", "project_one"})
		return err
	})
	add("hook-slug", "FROM metadata_catalog_relations r", `SELECT r.record_key FROM metadata_catalog_relations r
			JOIN metadata_catalog c ON c.workspace_key=r.workspace_key AND c.field=r.field AND c.record_key=r.record_key
			WHERE r.workspace_key=? AND r.field='documents' AND r.relation IN ('slugId','previousSlugIds') AND r.value_hash=?
			ORDER BY CASE r.relation WHEN 'slugId' THEN 0 ELSE 1 END, c.collection_order LIMIT 1`, func(ctx context.Context) error {
		_, err := s.WebhookDeliveryScopeFields(ctx, w, RecordKey{"documents", "missing"})
		return err
	})
	add("activities", "kind='activity'", `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id=? ORDER BY created_at DESC,id DESC LIMIT ?`, func(ctx context.Context) error {
		_, err := s.RecentResourceActivities(ctx, w, "project_one", 5)
		return err
	})
	add("cancel-delivery", "UPDATE webhook_deliveries", `UPDATE webhook_deliveries SET status='canceled',updated_at=?,completed_at=? WHERE workspace_key=? AND webhook_id=? AND kind<>'lifecycle' AND status IN ('pending','retrying')`, func(ctx context.Context) error {
		return s.CancelWebhookDeliveries(ctx, w, "hook")
	})
	add("finish-delivery", "UPDATE webhook_deliveries", `UPDATE webhook_deliveries SET status=?,attempt=?,next_attempt_at=?,lease_until=0,response_status=?,response_body=?,error_text=?,duration_ms=?,attempts=?,updated_at=?,completed_at=? WHERE id=? AND status='delivering' AND lease_until=? AND attempt=?`, func(ctx context.Context) error {
		job := domain.WebhookDelivery{ID: w + "-finish", WorkspaceKey: w, WebhookID: "hook", Status: "delivering", Payload: []byte("{}")}
		if _, err := s.EnqueueWebhookDelivery(ctx, job); err != nil {
			return err
		}
		_, err := s.CompleteWebhookDeliveryAttempt(ctx, job, WebhookDeliveryOutcome{Succeeded: true})
		if err != nil {
			return err
		}
		_, err = s.db.DB.ExecContext(ctx, "UPDATE webhook_deliveries SET status='delivering',attempt=0 WHERE id=?", job.ID)
		return err
	})
	add("chat-bindings", "FROM chat_bindings", "SELECT payload FROM chat_bindings WHERE workspace_key=? AND connection_id=? ORDER BY id", func(ctx context.Context) error {
		_, err := s.ChatBindings(ctx, w, w)
		return err
	})
	add("chat-initiatives", "FROM chat_initiative_bindings", "SELECT payload FROM chat_initiative_bindings WHERE workspace_key=? AND connection_id=? ORDER BY id LIMIT 1000", func(ctx context.Context) error {
		_, err := s.ChatInitiativeBindings(ctx, w, w, "")
		return err
	})
	add("chat-initiative", "FROM chat_initiative_bindings", "SELECT payload FROM chat_initiative_bindings WHERE workspace_key=? AND connection_id=? AND id=?", func(ctx context.Context) error {
		_, err := s.ChatInitiativeBinding(ctx, w, w, "missing")
		return err
	})
	for _, column := range []string{"user_id", "open_id"} {
		add("chat-"+column, "FROM chat_identities", "SELECT payload FROM chat_identities WHERE workspace_key=? AND connection_id=? AND "+column+"=?", func(ctx context.Context) error {
			_, err := s.chatIdentity(ctx, w, w, column, f.user)
			return err
		})
	}
	add("chat-action", "FROM chat_actions", "SELECT payload FROM chat_actions WHERE workspace_key=? AND connection_id=? AND id=? AND expires_at>?", func(ctx context.Context) error {
		_, err := s.GetChatAction(ctx, w, w, "missing")
		return err
	})
	add("chat-cursor", "UPDATE chat_domain_cursors", "UPDATE chat_domain_cursors SET seq=? WHERE workspace_key=? AND seq<?", func(ctx context.Context) error {
		return s.AdvanceChatDomainCursor(ctx, w, 1)
	})
	add("personal-status", "SELECT status FROM chat_jobs", "SELECT status FROM chat_jobs WHERE id=? AND workspace_key=? AND kind='personal'", func(ctx context.Context) error {
		_, err := s.PersonalChatJobStatus(ctx, w, w)
		return err
	})
	job := domain.ChatJob{ID: w, WorkspaceKey: w, ConnectionID: w, Kind: "personal", DedupKey: w, Payload: []byte("{}"), LeaseUntil: time.Unix(1, 0)}
	add("chat-enqueue", "INSERT INTO chat_jobs", `INSERT INTO chat_jobs(id,workspace_key,connection_id,kind,dedup_key,payload,status,attempts,run_at,lease_until,last_error) SELECT ?,?,?,?,?,?,'pending',0,?,0,'' WHERE EXISTS(SELECT 1 FROM chat_integrations WHERE workspace_key=? AND connection_id=?) ON CONFLICT DO NOTHING`, func(ctx context.Context) error {
		if _, err := s.EnqueueChatJob(ctx, job); err != nil {
			return err
		}
		_, err := s.db.DB.ExecContext(ctx, "DELETE FROM chat_jobs WHERE id=?", w)
		return err
	})
	add("chat-finish", "UPDATE chat_jobs", `UPDATE chat_jobs SET status=?,run_at=?,lease_until=0,last_error=? WHERE id=? AND workspace_key=? AND connection_id=? AND status='processing' AND lease_until=? AND attempts=?`, func(ctx context.Context) error {
		if _, err := s.EnqueueChatJob(ctx, job); err != nil {
			return err
		}
		restore := func() error {
			_, err := s.db.DB.ExecContext(ctx, "UPDATE chat_jobs SET status='processing',lease_until=? WHERE id=?", job.LeaseUntil.UnixMilli(), w)
			return err
		}
		if err := restore(); err != nil {
			return err
		}
		if err := s.FinishChatJob(ctx, job, "completed", time.Now(), ""); err != nil {
			return err
		}
		return restore()
	})
	delivery := func(ctx context.Context) error {
		return bounded.mutateNotificationDelivery(ctx, w, "delivery", func(*sqlTx, *domain.NotificationDelivery) error { return nil }, true)
	}
	add("delivery-size", "SELECT COALESCE(OCTET_LENGTH(data)", `SELECT COALESCE(OCTET_LENGTH(data),0) FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=? FOR UPDATE`, delivery)
	add("delivery-lock", "SELECT data FROM workspace_content_records", `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=? FOR UPDATE`, delivery)
	add("delivery-notification", "kind='notification' AND id=?", `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?`, func(ctx context.Context) error {
		_, err := s.NotificationDeliverySnapshot(ctx, w, NotificationDeliverySelection{Statuses: []string{"pending"}}, time.Now())
		return err
	})
	return probes
}

// Delivery renders a size check and a projection for each source. Use
// the field order of the corresponding b92134246 callers for both controls.
func (f identityPlanFixture) identityDisplayProbes(base scaleFixture, issue domain.Issue) []identityProbe {
	var result []identityProbe
	for _, d := range []struct {
		name, w, id, table, where, key string
		fields                         []string
	}{
		{"notification", f.key, f.id, "workspace_content_records", "workspace_key=? AND kind='notification' AND id=?", "notice", []string{"id", "type", "issueId", "reviewId", "title", "text", "actor.id", "actor.name", "actor.displayName", "actor.email", "actor.avatarUrl", "actor.app", "actor.builtinAgent", "sourceType", "sourceId", "projectId", "payload.updates", "createdAt", "archivedAt", "deletedAt"}},
		{"issue", base.data.Workspace.URLKey, base.data.Workspace.ID, "issue_records", "workspace_key=? AND id=?", issue.ID, []string{"id", "identifier", "title", "team.id"}},
	} {
		run := func(ctx context.Context) error {
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			_, err := f.deliveryDisplayColumns(WithDeliveryWorkspace(ctx, d.id), owner, d.w, d.table, d.where, []any{d.w, d.key}, d.fields)
			return err
		}
		var columns, sizes []string
		for _, field := range d.fields {
			col := "COALESCE(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4), '$." + field + "')), 'null'),'')"
			columns = append(columns, col)
			sizes = append(sizes, "COALESCE(OCTET_LENGTH("+col+"),0)")
		}
		from := " FROM " + d.table + " WHERE " + d.where
		result = append(result, identityProbe{name: d.name + "-size", match: "SELECT COALESCE(OCTET_LENGTH(", run: run, main: planControl("SELECT "+strings.Join(sizes, "+")+from, 0, 1)},
			identityProbe{name: d.name + "-display", match: "SELECT COALESCE(NULLIF(", run: run, main: planControl("SELECT "+strings.Join(columns, ",")+from, 0, 1)})
	}
	return result
}
