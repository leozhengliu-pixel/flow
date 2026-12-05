package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The seed has a stale installation identity and an icon without a recorded
// owner. Startup repairs an incomplete catalog before the identity and upload
// backfills run against the installed records.
func TestStartupRepairsCatalogAndApplicationIdentity(t *testing.T) {
	config := preparationDatabase(t)
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenDatabaseContext(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
			t.Fatal("opened without metadata and journal readiness")
		}
		return repo
	}
	ctx := WithColdWork(t.Context(), "startup fixture")
	repo := open()
	user, token, err := repo.Register(ctx, "SW557 owner", idgen.New("sw557-")+"@example.test", "sw557-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyEmail(ctx, token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	created, err := repo.CreateWorkspace(ContextWithActor(ctx, user), "SW557 legacy", "sw557-legacy", "us")
	if err != nil {
		t.Fatal(err)
	}
	icon := "oauth_app_icon_sw557.png"
	client := idgen.New("sw557-client-")
	if err := repo.MutateWorkspace(WithMetadataFields(ctx, "oauthApplications"), created.Workspace.URLKey, "scale_p21_sw557.application", "", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{
			ID: idgen.New("sw557-application-"), ClientID: client, Name: "Current identity", LogoURL: "/uploads/" + icon,
			CreatorID: user.ID, Scopes: []string{"read"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	installed, err := repo.InstallApplication(ctx, created.Workspace.URLKey, domain.ApplicationInstallation{
		ClientID: client, Name: "Stale identity", AvatarURL: "https://example.test/stale.png",
		Scopes: []string{"read"}, TeamIDs: []string{created.Teams[0].ID}, InstalledBy: user.ID, Active: true,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	workspace := created.Workspace.URLKey
	if err := repo.ResetMetadataCatalogBackfill(ctx, workspace, "oauthApplications"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateWorkspace(ContextWithActor(ctx, user), "SW557 bounded", "sw557-bounded", "us"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	var head string
	for _, wantRecorded := range []int{1, 0} {
		repo := open()
		if keys := repo.WorkspaceKeys(); !slices.Equal(keys, []string{"sw557-bounded", "sw557-legacy"}) {
			t.Fatalf("installed workspace keys = %v", keys)
		}
		var readiness BoundedMetadataPreparation
		if err := repo.boundedMetadataReadiness(ctx, &readiness); err != nil || !readiness.Ready {
			t.Fatalf("startup coverage = %+v, %v", readiness, err)
		}
		if err := repo.SyncAllApplicationIdentities(ctx); err != nil {
			t.Fatal(err)
		}
		if recorded, err := repo.BackfillUploadOwners(ctx); err != nil || recorded != wantRecorded {
			t.Fatalf("upload owners recorded = %d, want %d: %v", recorded, wantRecorded, err)
		}
		var name, avatar string
		if err := repo.db.QueryRowContext(ctx, `SELECT name,avatar_url FROM auth_users WHERE id=?`, installed.UserID).Scan(&name, &avatar); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		if err := repo.db.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE id=?`, installed.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var installation domain.ApplicationInstallation
		if err := json.Unmarshal(raw, &installation); err != nil || installation.Name != "Current identity" || installation.AvatarURL != "/uploads/"+icon || name != installation.Name || avatar != installation.AvatarURL {
			t.Fatalf("startup identity mismatch: user=%q %q, installation=%q %q, %v", name, avatar, installation.Name, installation.AvatarURL, err)
		}
		var owners int
		if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_uploads WHERE id=? AND workspace_key=? AND user_id=? AND purpose=?`, StoredUploadID(icon), workspace, user.ID, FileUploadPurposeOAuthAppIcon).Scan(&owners); err != nil || owners != 1 {
			t.Fatalf("persisted icon owners = %d, %v", owners, err)
		}
		gotHead := scaleHeadOf(t, repo, created.Workspace.ID)
		if head != "" && gotHead != head {
			t.Fatalf("idempotent startup moved journal cursor: %s -> %s", head, gotHead)
		}
		head = gotHead
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// completeCatalog runs the metadata catalog backfill over every
// collection to completion (what the load rig does before a bounded start).
func completeCatalog(ctx context.Context, s *SQLiteStore) error {
	cursor := metadataCollectionCursor{}
	for {
		var err error
		cursor, err = s.nextMetadataCatalogCollection(ctx, cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		next, nextKind := cursor.Workspace, cursor.Field
		status, err := s.MetadataCatalogStatus(ctx, next, nextKind)
		if err != nil {
			return err
		}
		if status.Complete {
			if err := s.ResetMetadataCatalogBackfill(ctx, next, nextKind); err != nil {
				return err
			}
		}
		for {
			progress, err := s.BackfillMetadataCatalog(ctx, next, nextKind)
			if err != nil && !errors.Is(err, ErrConcurrentWrite) {
				return err
			}
			if err == nil && progress.Complete {
				break
			}
		}
	}
}

func copyDatabase(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		source, err := os.Open(from + suffix)
		if os.IsNotExist(err) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		target, err := os.Create(to + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(target, source); err != nil {
			t.Fatal(err)
		}
		_ = source.Close()
		if err := target.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

var (
	boundedStartupTimes = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	boundedStartupIDs   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[a-z0-9_-]+-[0-9a-f]{16,}|[a-z0-9]*_?\d{16,}_[a-z0-9]+|\b\d{13,}\b`)
)

// dump renders every row of every table, timestamps and
// generated ids masked, sorted.
func boundedStartupDump(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(context.Background(), `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	var lines []string
	for _, table := range tables {
		query := `SELECT * FROM "` + table + `"`
		if table == "workspace_cache_revisions" {
			// The shard a write bumps is random: compare the sums.
			query = `SELECT workspace_key,kind,SUM(revision) FROM workspace_cache_revisions GROUP BY workspace_key,kind`
		}
		rows, err := db.QueryContext(context.Background(), query)
		if err != nil {
			continue // a virtual table without a readable shadow
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			cells := make([]string, len(values))
			for i, value := range values {
				if raw, ok := value.([]byte); ok {
					value = string(raw)
				}
				cells[i] = columns[i] + "=" + fmt.Sprint(value)
			}
			line := table + ": " + strings.Join(cells, " | ")
			line = boundedStartupTimes.ReplaceAllString(line, "<time>")
			line = boundedStartupIDs.ReplaceAllString(line, "<id>")
			lines = append(lines, line)
		}
		rows.Close()
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
