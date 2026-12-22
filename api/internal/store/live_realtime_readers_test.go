package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestLiveRealtimeReadersPropagateErrors(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	wsID := f.data.Workspace.ID
	publicTeam := f.data.Teams[0].ID
	privateTeam := idgen.New("team_prv_")
	issueID := idgen.New("issue_")
	docID := idgen.New("doc_")
	oversizedDocID := idgen.New("doc_big_")
	corruptDocID := idgen.New("doc_bad_")
	corruptViewID := idgen.New("view_bad_")

	if err := f.MutateWorkspace(WithColdWork(t.Context(), "seed live reader error fixture"), ws, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Teams = append(data.Teams, domain.Team{ID: privateTeam, Key: "PRV", Name: "Private", Private: true})
		data.TeamSettings[privateTeam] = domain.TeamSettings{TeamID: privateTeam, Access: "private"}
		state := data.States[0]
		data.Issues = append(data.Issues, domain.Issue{
			ID: issueID, Identifier: "PUB-901", Number: 901, Title: "Moved Issue",
			Team:  data.Teams[0],
			State: state, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		data.Documents = append(data.Documents, domain.Document{
			ID: docID, SlugID: "doc-slug-" + docID, Title: "Linked Doc",
			IssueID: issueID, IssueTeamID: publicTeam,
			Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Move the issue to the private team in issue_records while leaving the
	// document row's cached issueTeamId pointing at the old public team.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE issue_records SET team_id=? WHERE workspace_key=? AND id=?`, privateTeam, ws, issueID); err != nil {
		t.Fatal(err)
	}

	policy, _, err := f.ReadLiveEventPolicy(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("document-comment-query-error-not-swallowed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "workspace_content_records") && strings.Contains(q, "kind='comment'") {
				cancel()
			}
		})
		_, _, _, _, err := f.ReadLiveRealtimeDocument(observed, ws, docID, true, false, policy)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadLiveRealtimeDocument swallowed comment query error: err=%v want context.Canceled", err)
		}
	})

	t.Run("presence-issue-team-lookup-error-not-swallowed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "SELECT team_id FROM issue_records") {
				cancel()
			}
		})
		query := IssueRecordQuery{Workspace: ws, Access: &IssueRecordAccess{UserID: f.data.Viewer.ID, WorkspaceID: wsID, Admin: true}}
		_, docs, err := f.ReadLivePresenceVisibility(observed, ws, nil, []string{docID}, query, policy)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadLivePresenceVisibility swallowed issue team lookup error and returned docs=%+v err=%v", docs, err)
		}
	})

	t.Run("presence-oversized-and-corrupt-document-not-swallowed", func(t *testing.T) {
		huge, err := json.Marshal(domain.Document{
			ID: oversizedDocID, SlugID: "big-" + oversizedDocID, Title: "Huge",
			Content: strings.Repeat("a", MetadataRecordPageMaxBytes+4096),
			Creator: f.data.Viewer,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(),
			`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'documents',?,9999,?)`,
			ws, oversizedDocID, huge); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(),
			`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'documents',?,10000,?)`,
			ws, corruptDocID, []byte(`{"id":123}`)); err != nil {
			t.Fatal(err)
		}
		query := IssueRecordQuery{Workspace: ws, Access: &IssueRecordAccess{UserID: f.data.Viewer.ID, WorkspaceID: wsID, Admin: true}}
		if _, _, err := f.ReadLivePresenceVisibility(t.Context(), ws, nil, []string{oversizedDocID}, query, policy); !errors.Is(err, ErrEventSourceBudget) {
			t.Fatalf("oversized presence document: got err=%v want ErrEventSourceBudget", err)
		}
		if _, _, err := f.ReadLivePresenceVisibility(t.Context(), ws, nil, []string{corruptDocID}, query, policy); err == nil {
			t.Fatal("corrupt presence document JSON error was swallowed")
		}
	})

	t.Run("policy-record-corrupt-json-not-swallowed", func(t *testing.T) {
		if _, err := f.db.ExecContext(t.Context(),
			`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'savedViews',?,9999,?)`,
			ws, corruptViewID, []byte(`{"projectId":123}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.ReadLiveRealtimePolicyRecord(t.Context(), ws, wsID, []string{"savedViews"}, corruptViewID); err == nil {
			t.Fatal("corrupt policy record JSON error was swallowed")
		}
	})
}

func TestLiveRealtimeLookupExplainBounded(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	wsID := f.data.Workspace.ID
	teamID := f.data.Teams[0].ID
	initID := idgen.New("init_scale_")

	if err := f.MutateWorkspace(WithColdWork(t.Context(), "seed explain initiative"), ws, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: initID, Name: "Scale Initiative", LeadTeamID: teamID, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	policy, _, err := f.ReadLiveEventPolicy(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}

	// Seed parent marker for initiativeUpdates so the split-updates lookup runs.
	markerKey := fmt.Sprintf("%x", sha256.Sum256([]byte("parent:"+initID)))
	if _, err := f.db.ExecContext(t.Context(),
		`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'initiativeUpdates',?,0,?)`,
		ws, markerKey, []byte(fmt.Sprintf(`{"parent":%q,"null":false}`, initID))); err != nil {
		t.Fatal(err)
	}

	seedRange := func(first, end int) {
		const batch = 250
		now := time.Now().UTC().Format(issueRecordTimestamp)
		for start := first; start < end; start += batch {
			stop := min(start+batch, end)
			docVals, catVals, relVals := make([]string, 0, stop-start), make([]string, 0, stop-start), make([]string, 0, stop-start)
			docArgs, catArgs, relArgs := make([]any, 0, (stop-start)*4), make([]any, 0, (stop-start)*8), make([]any, 0, (stop-start)*5)
			initRelVals, initUpdVals := make([]string, 0, stop-start), make([]string, 0, stop-start)
			initRelArgs, initUpdArgs := make([]any, 0, (stop-start)*4), make([]any, 0, (stop-start)*4)
			for i := start; i < stop; i++ {
				id := fmt.Sprintf("document_scale_%06d", i)
				slug := fmt.Sprintf("doc-scale-slug-%06d", i)
				rawDoc := []byte(fmt.Sprintf(`{"id":%q,"slugId":%q,"title":"Doc %d","teamIds":[%q],"creator":{"id":%q}}`, id, slug, i, teamID, f.data.Viewer.ID))
				docVals = append(docVals, "(?,'documents',?,?,?)")
				docArgs = append(docArgs, ws, id, i+10, rawDoc)
				catVals = append(catVals, "(?,'documents',?,?,?,0,?,0,?,?,0)")
				catArgs = append(catArgs, ws, id, i+10, "1", rawDoc, now, now)
				relVals = append(relVals, "(?,'documents',?,'slugId',?,?)")
				relArgs = append(relArgs, ws, id, metadataFingerprint([]byte(slug)), slug)

				irKey := fmt.Sprintf("ir_%06d", i)
				irRaw := []byte(fmt.Sprintf(`{"id":%q,"type":"parent","initiativeId":"other_%06d","relatedInitiativeId":"parent_%06d"}`, irKey, i, i))
				initRelVals = append(initRelVals, "(?,'initiativeRelations',?,?,?)")
				initRelArgs = append(initRelArgs, ws, irKey, i+10, irRaw)

				iuKey := fmt.Sprintf("iu_%06d", i)
				iuRaw := []byte(fmt.Sprintf(`{"parent":"other_%06d","item":{"id":%q,"body":"update"}}`, i, iuKey))
				initUpdVals = append(initUpdVals, "(?,'initiativeUpdates',?,?,?)")
				initUpdArgs = append(initUpdArgs, ws, iuKey, i+10, iuRaw)
			}
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, st := range []struct {
				q    string
				args []any
			}{
				{`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES ` + strings.Join(docVals, ","), docArgs},
				{`INSERT INTO metadata_catalog(workspace_key,field,record_key,collection_order,version,body_bytes,summary,omitted,created_at,updated_at,archived) VALUES ` + strings.Join(catVals, ","), catArgs},
				{`INSERT INTO metadata_catalog_relations(workspace_key,field,record_key,relation,value_hash,value) VALUES ` + strings.Join(relVals, ","), relArgs},
				{`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES ` + strings.Join(initRelVals, ","), initRelArgs},
				{`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES ` + strings.Join(initUpdVals, ","), initUpdArgs},
			} {
				if _, err := tx.ExecContext(t.Context(), st.q, st.args...); err != nil {
					tx.Rollback()
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		// Mark documents catalog complete so indexed slug lookup executes.
		if _, err := f.db.ExecContext(t.Context(), `DELETE FROM metadata_catalog_collections WHERE workspace_key=? AND field='documents'`, ws); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO metadata_catalog_collections(workspace_key,field,last_record_key,started,phase,omissions,digest,revision) VALUES(?,'documents','',1,2,0,'','1')`, ws); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"workspace_metadata_records", "metadata_catalog", "metadata_catalog_relations"} {
			stmt := "ANALYZE " + table
			if f.dialect == "mysql" {
				stmt = "ANALYZE TABLE " + table
			} else if f.dialect == "postgres" {
				stmt = "VACUUM (ANALYZE) " + table
			}
			rows, err := f.db.QueryContext(t.Context(), stmt)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
			}
			rows.Close()
		}
	}

	assertExplainMaxRows := func(label, query string, args []any, wantIndex string, maxRows int64) int64 {
		t.Helper()
		if f.dialect == "sqlite" {
			rows, err := f.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				t.Fatalf("%s sqlite explain: %v", label, err)
			}
			defer rows.Close()
			var plan strings.Builder
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan.WriteString(detail + "\n")
			}
			text := plan.String()
			if strings.Contains(text, "SCAN workspace_metadata_records") {
				t.Fatalf("%s scanned workspace_metadata_records:\n%s", label, text)
			}
			if wantIndex != "" && !strings.Contains(text, wantIndex) {
				t.Fatalf("%s missing index %q:\n%s", label, wantIndex, text)
			}
			return 0
		}
		if f.dialect == "postgres" {
			var raw []byte
			if err := f.db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
				t.Fatalf("%s postgres explain: %v", label, err)
			}
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			var maxActual int64
			usedIndex := false
			var walk func(any)
			walk = func(node any) {
				switch v := node.(type) {
				case map[string]any:
					if ar, ok := v["Actual Rows"].(float64); ok {
						loops := float64(1)
						if al, ok := v["Actual Loops"].(float64); ok && al > 0 {
							loops = al
						}
						if total := int64(ar * loops); total > maxActual {
							maxActual = total
						}
					}
					if idx, ok := v["Index Name"].(string); ok && wantIndex != "" && strings.Contains(idx, wantIndex) {
						usedIndex = true
					}
					if nt, ok := v["Node Type"].(string); ok && nt == "Seq Scan" {
						t.Fatalf("%s used Seq Scan on postgres: %s", label, string(raw))
					}
					for _, child := range v {
						walk(child)
					}
				case []any:
					for _, child := range v {
						walk(child)
					}
				}
			}
			walk(decoded)
			if wantIndex != "" && !usedIndex {
				t.Fatalf("%s did not use index %q on postgres: %s", label, wantIndex, string(raw))
			}
			if maxActual > maxRows {
				t.Fatalf("%s postgres actual rows=%d > max=%d: %s", label, maxActual, maxRows, string(raw))
			}
			t.Logf("%s postgres actual_rows=%d", label, maxActual)
			return maxActual
		}
		// MySQL 8.4: EXPLAIN ANALYZE reports exact actual rows per operator; EXPLAIN FORMAT=JSON confirms index.
		var jsonPlan []byte
		if err := f.db.QueryRowContext(t.Context(), "EXPLAIN FORMAT=JSON "+query, args...).Scan(&jsonPlan); err != nil {
			t.Fatalf("%s mysql explain json: %v", label, err)
		}
		if wantIndex != "" && !strings.Contains(string(jsonPlan), wantIndex) {
			t.Fatalf("%s missing index %q on mysql: %s", label, wantIndex, string(jsonPlan))
		}
		if strings.Contains(string(jsonPlan), `"access_type": "ALL"`) {
			t.Fatalf("%s full table scan on mysql: %s", label, string(jsonPlan))
		}
		var tree string
		if err := f.db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+query, args...).Scan(&tree); err != nil {
			t.Fatalf("%s mysql explain analyze: %v", label, err)
		}
		re := regexp.MustCompile(`actual time=[^)]*rows=([0-9]+(?:\.[0-9]+)?)\s+loops=([0-9]+)`)
		var maxActual int64
		for _, m := range re.FindAllStringSubmatch(tree, -1) {
			r, _ := strconv.ParseFloat(m[1], 64)
			l, _ := strconv.ParseFloat(m[2], 64)
			if total := int64(r * l); total > maxActual {
				maxActual = total
			}
		}
		if maxActual > maxRows {
			t.Fatalf("%s mysql actual rows=%d > max=%d:\n%s", label, maxActual, maxRows, tree)
		}
		t.Logf("%s mysql actual_rows=%d", label, maxActual)
		return maxActual
	}

	type capturedSQL struct {
		query string
		args  []any
	}
	capture := func(fn func(ctx context.Context)) []capturedSQL {
		var list []capturedSQL
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, a []any) {
			list = append(list, capturedSQL{query: q, args: append([]any{}, a...)})
		})
		fn(ctx)
		return list
	}

	prev := 0
	var rowsAt1000 map[string]int64
	for _, size := range []int{1000, 10000} {
		seedRange(prev, size)
		prev = size
		rows := map[string]int64{}

		// 1. Deleted document event (allowSlug=false): ONLY 1 PK query, zero slug lookup.
		deletedSQL := capture(func(ctx context.Context) {
			_, _, _, missing, err := f.ReadLiveRealtimeDocument(ctx, ws, "document_deleted_missing", false, false, policy)
			if err != nil || !missing {
				t.Fatalf("size=%d deleted doc: missing=%v err=%v", size, missing, err)
			}
		})
		if len(deletedSQL) != 1 {
			t.Fatalf("size=%d deleted doc ran %d queries (want 1 PK query only): %+v", size, len(deletedSQL), deletedSQL)
		}
		rows["deleted_doc"] = assertExplainMaxRows(fmt.Sprintf("deleted_doc/%d", size), deletedSQL[0].query, deletedSQL[0].args, "", 1)

		// 2. Presence slug lookup (hit and miss): indexed via metadata_catalog_relation_idx.
		query := IssueRecordQuery{Workspace: ws, Access: &IssueRecordAccess{UserID: f.data.Viewer.ID, WorkspaceID: wsID, Admin: true}}
		targetSlug := "doc-scale-slug-000500"
		presSQL := capture(func(ctx context.Context) {
			_, docs, err := f.ReadLivePresenceVisibility(ctx, ws, nil, []string{targetSlug, "doc-scale-slug-missing"}, query, policy)
			if err != nil {
				t.Fatalf("size=%d presence slug: %v", size, err)
			}
			if _, ok := docs[targetSlug]; !ok {
				t.Fatalf("size=%d presence did not resolve existing slug %s", size, targetSlug)
			}
			if _, ok := docs["doc-scale-slug-missing"]; ok {
				t.Fatalf("size=%d presence unexpectedly matched missing slug", size)
			}
		})
		sawSlugIdx := false
		for i, st := range presSQL {
			if strings.Contains(st.query, "slugId") && strings.Contains(st.query, "FROM workspace_metadata_records") {
				t.Fatalf("size=%d presence scanned workspace_metadata_records for slugId: %s", size, st.query)
			}
			if strings.Contains(st.query, "FROM metadata_catalog_relations") {
				sawSlugIdx = true
				r := assertExplainMaxRows(fmt.Sprintf("presence_slug_%d/%d", i, size), st.query, st.args, "metadata_catalog_relation_idx", 1)
				if r > rows["presence_slug"] {
					rows["presence_slug"] = r
				}
			}
		}
		if !sawSlugIdx {
			t.Fatalf("size=%d presence did not use metadata_catalog_relations index", size)
		}

		// 3. initiativeRelations bounded PK prefix read (<= 257 rows, returns ErrEventSourceBudget).
		initRelSQL := capture(func(ctx context.Context) {
			_, _, _, _, err := f.ReadLiveRealtimeInitiative(ctx, ws, initID, false)
			if !errors.Is(err, ErrEventSourceBudget) {
				t.Fatalf("size=%d large initiativeRelations expected ErrEventSourceBudget, got %v", size, err)
			}
		})
		sawInitRel := false
		for _, st := range initRelSQL {
			if strings.Contains(st.query, "field='initiativeRelations'") {
				sawInitRel = true
				rows["init_relations"] = assertExplainMaxRows(fmt.Sprintf("init_relations/%d", size), st.query, st.args, "", liveInitiativeCollectionLimit+1)
			}
		}
		if !sawInitRel {
			t.Fatalf("size=%d did not capture initiativeRelations query", size)
		}

		// 4. initiativeUpdates bounded PK prefix read (<= 257 rows).
		updSQL := `SELECT collection_order,record_key,CASE WHEN ` + metadataByteLength(f.dialect, "data") + `<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='initiativeUpdates' ORDER BY record_key ASC LIMIT ?`
		rows["init_updates"] = assertExplainMaxRows(fmt.Sprintf("init_updates/%d", size), updSQL, []any{256 << 10, ws, liveInitiativeCollectionLimit + 1}, "", liveInitiativeCollectionLimit+1)

		if size == 1000 {
			rowsAt1000 = rows
		} else if f.dialect != "sqlite" {
			for k, r10000 := range rows {
				if r10000 > rowsAt1000[k] {
					t.Fatalf("%s rows grew with workspace size: at 1000=%d, at 10000=%d", k, rowsAt1000[k], r10000)
				}
			}
		}
	}
}
