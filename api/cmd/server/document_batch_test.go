package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (f referenceFixture) resourceState(t *testing.T) any {
	t.Helper()
	reader := &scaleTriageWriterFixture{reader: &scaleDatabase{config: store.DatabaseConfig{Driver: f.db.driver}, reader: f.db.DB}}
	ws := f.data.Workspace.URLKey
	return []any{
		f.syncState(t),
		reader.rows(t, "SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('documents','projects','trash') ORDER BY field,record_key", ws),
		reader.rows(t, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? AND field IN ('documents','projects','trash') ORDER BY field,record_key", ws),
	}
}

func TestDocumentBatchStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedReferenceRows(t, 12, 102, 4, referenceSeedOptions{afterProjects: seedBatchResources})
	rec := resourceRecorder(t)
	var single resourceCounts
	for _, n := range []int{1, 50} {
		keys := make([]store.RecordKey, n)
		for i := range keys {
			keys[i] = batchDocumentKey(n - 1 - i)
		}
		w, count, _ := f.readResources(t, rec, f.documentRequest(t, keys), true)
		var batch store.RecordBatch
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &batch) != nil || len(batch.Items) != n {
			t.Fatalf("size %d HTTP %d, items %d", n, w.Code, len(batch.Items))
		}
		for i, item := range batch.Items {
			if item.Key != keys[i] || item.Version == "" || item.Missing || item.Omitted {
				t.Fatalf("unexpected item %d", i)
			}
		}
		if count.statements["directory"] != 1 || count.statements["memberships"] != 1 || count.statements["projectionSizes"] != 1 {
			t.Errorf("size %d expected one document projection: %v", n, count.statements)
		}
		if n == 1 {
			single = count
		} else if count.tx > single.tx || count.statements["authority"] > single.statements["authority"] {
			t.Errorf("more transactions or policy reads than one document: %v vs %v", count, single)
		}
	}
}

type documentBatchPaths struct {
	windows, points int
}

func (p *documentBatchPaths) observe(q string) {
	if resourceSQLGroup(q) != "directory" || !calledFrom(".BeginDocumentRead") {
		return
	}
	if outageInWriter("scaleDocumentMetadata") {
		p.points++
	} else if outageInWriter("scaleBatch") {
		p.windows++
	}
}

func (p documentBatchPaths) check(t *testing.T, size int, grouped bool) {
	t.Helper()
	want := documentBatchPaths{points: size}
	if grouped {
		want = documentBatchPaths{windows: 1}
	}
	if p != want {
		t.Fatalf("document projections for %d keys: got %+v, want %+v", size, p, want)
	}
}

func TestDocumentBatchDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedReferenceRows(t, 12, 102, 4, referenceSeedOptions{afterProjects: func(d *domain.Bootstrap) {
		seedBatchResources(d)
		docs := d.Documents[len(d.Documents)-50:]
		docs[1].Restricted = true
		docs[2].PreviousSlugIDs = append(docs[2].PreviousSlugIDs, docs[1].SlugID)
		docs[3].ProjectIDs = []string{d.Projects[0].ID}
		docs[4].Content = strings.Repeat("x", 150<<10)
		docs[5].Content = strings.Repeat("y", 150<<10)
		d.Trash = append(d.Trash, trashWindowDocument("removed-document", "Deleted", d.Teams[0].ID, d.Viewer, time.Now().UTC()))
	}})
	before := f.resourceState(t)
	key := func(id string) store.RecordKey { return store.RecordKey{Kind: "documents", ID: id} }
	read := func(keys []store.RecordKey, grouped bool) store.RecordBatch {
		t.Helper()
		var paths documentBatchPaths
		r := f.documentRequest(t, keys)
		w := f.serveSync(t, r.WithContext(store.WithSQLStatementObserver(r.Context(), paths.observe)), 200)
		paths.check(t, len(keys), grouped)
		var result store.RecordBatch
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != len(keys) || result.AuthzEpoch == "" {
			t.Fatalf("invalid batch of %d", len(keys))
		}
		if f.repository.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("retained document work")
		}
		return result
	}
	compare := func(keys []store.RecordKey, grouped bool) store.RecordBatch {
		t.Helper()
		got := read(keys, grouped)
		var want store.RecordBatch
		remaining := store.MetadataRecordPageMaxBytes - 4096
		for _, k := range keys {
			one := read([]store.RecordKey{k}, false)
			want.AuthzEpoch = one.AuthzEpoch
			item := one.Items[0]
			if len(mustJSON(t, item))+1 > remaining && len(item.Data) > 0 {
				item.Data, item.Omitted, item.Detail = nil, true, &item.Key
			}
			remaining -= len(mustJSON(t, item)) + 1
			want.Items = append(want.Items, item)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatal("batch differs from individual answers, versions, history or order")
		}
		return got
	}
	keys := []store.RecordKey{batchDocumentKey(2), batchDocumentKey(1), key("missing"), key("document-000000000002"), key("former-batch-document-03"), key("renamed-000000000001"), batchDocumentKey(2)}
	got := compare(keys, true)
	for _, i := range []int{1, 2, 3} {
		if !reflect.DeepEqual(got.Items[i], store.MetadataRecord{Key: keys[i], Missing: true}) {
			t.Fatalf("item %d was not an anonymous miss", i)
		}
	}
	for _, i := range []int{0, 4, 5, 6} {
		var doc scaleDocumentSummary
		if json.Unmarshal(got.Items[i].Data, &doc) != nil || len(doc.Revisions) != 1 || !doc.Revisions[0].BodyOmitted {
			t.Fatalf("missing history for item %d", i)
		}
	}
	p := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	for _, teams := range [][]string{{}, {f.data.Teams[0].ID}} {
		credential := &domain.APIKey{ID: "selected-reader", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: teams}
		selected := func(refs []store.RecordKey) store.RecordBatch {
			t.Helper()
			var paths documentBatchPaths
			ctx := store.WithSQLStatementObserver(p.literalRequest(f.viewer, credential, nil).Context(), paths.observe)
			r := f.documentRequest(t, refs).WithContext(ctx)
			r, closeReads := beginRequestResourceReads(r)
			defer closeReads()
			w := httptest.NewRecorder()
			f.service.syncBatch(w, r)
			paths.check(t, len(refs), len(refs) > 1)
			var batch store.RecordBatch
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &batch) != nil || len(batch.Items) != len(refs) {
				t.Fatalf("selected batch HTTP %d", w.Code)
			}
			return batch
		}
		batch := selected(keys)
		for i, k := range keys {
			one := selected([]store.RecordKey{k})
			if batch.AuthzEpoch != one.AuthzEpoch || !reflect.DeepEqual(batch.Items[i], one.Items[0]) {
				t.Fatalf("selected projection changed item %d", i)
			}
		}
	}
	large := []store.RecordKey{batchDocumentKey(4), batchDocumentKey(5), batchDocumentKey(0)}
	got = compare(large, true)
	if !got.Items[1].Omitted || got.Items[2].Omitted {
		t.Fatal("wrong detail boundary")
	}
	// Limit the read to the largest single request's measured peak.
	f.repository.MetadataWorkPeakForTesting()
	for _, k := range large {
		read([]store.RecordKey{k}, false)
	}
	peak := f.repository.MetadataWorkPeakForTesting()
	func() {
		defer f.repository.SetMetadataWorkLimitForTesting(peak)()
		if !reflect.DeepEqual(read(large, false), got) {
			t.Fatal("optional selection changed the answer under pressure")
		}
	}()
	f.serveSync(t, f.documentRequest(t, append(keys, store.RecordKey{Kind: "issues", ID: referenceIssue(0)})), 400)
	f.serveSync(t, f.documentRequest(t, make([]store.RecordKey, 51)), 400)
	removed := key("removed-document")
	t.Run("middle refusal", func(t *testing.T) {
		// The trash match selects individual reads. Refuse the second
		// projection after the first document has been added to the batch.
		refs := []store.RecordKey{batchDocumentKey(0), batchDocumentKey(2), removed}
		var paths documentBatchPaths
		attempts, refusals := 0, 0
		ctx := store.WithSQLStatementObserver(p.literalRequest(f.viewer, nil, nil).Context(), func(q string) {
			paths.observe(q)
			if resourceSQLGroup(q) == "projectionSizes" && outageInWriter("scaleDocumentMetadata") {
				attempts++
				if attempts == 2 {
					t.Cleanup(f.repository.SetMetadataWorkLimitForTesting(1))
				}
			}
		})
		stop := f.repository.ObserveMetadataWorkForTesting(func(_, _ int, refused bool) {
			if refused && calledFrom(".admitDocumentProjection") {
				refusals++
			}
		})
		r, closeReads := beginRequestResourceReads(f.documentRequest(t, refs).WithContext(ctx))
		w := httptest.NewRecorder()
		f.service.syncBatch(w, r)
		closeReads()
		stop()
		paths.check(t, 1, false)
		if attempts != 2 || refusals != 1 || w.Code != 503 || bytes.Contains(w.Body.Bytes(), []byte(`"items"`)) || bytes.Contains(w.Body.Bytes(), []byte(refs[0].ID)) {
			t.Fatalf("point attempts=%d refusals=%d HTTP %d, want second refused without partial results", attempts, refusals, w.Code)
		}
		if f.repository.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("retained document work after refusal")
		}
	})
	restoreKeys := []store.RecordKey{removed, batchDocumentKey(0)}
	deleted := compare(restoreKeys, false)
	if !reflect.DeepEqual(deleted.Items[0], store.MetadataRecord{Key: removed, Missing: true}) {
		t.Fatal("deleted document was not an anonymous miss")
	}
	if !reflect.DeepEqual(before, f.resourceState(t)) {
		t.Fatal("document reads changed records, versions, history, counts or events")
	}

	restore := p.literalRequest(f.data.Viewer, nil, nil)
	restore.SetPathValue("id", "trash-"+removed.ID)
	w := httptest.NewRecorder()
	f.service.restoreTrashEntry(w, restore)
	var restored domain.Document
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &restored) != nil || restored.ID != removed.ID || restored.Version == 0 {
		t.Fatalf("document restore HTTP %d, want a versioned document", w.Code)
	}
	live := compare(restoreKeys, true)
	item := live.Items[0]
	var doc scaleDocumentSummary
	if item.Missing || json.Unmarshal(item.Data, &doc) != nil || doc.ID != restored.ID || doc.Content != "restore body" || doc.Version != restored.Version {
		t.Fatal("next batch did not return the restored document")
	}
	if item.Version == "" || item.Version != live.Items[1].Version || item.Version == deleted.Items[1].Version {
		t.Fatal("restored batch did not share the new revision")
	}

	// Change the revision at delivery or revoke membership as the SQL reader
	// rechecks live access. Keep the first refusal visible to this test.
	for _, change := range []struct {
		status int
		check  string
	}{
		{409, ".ResourceWindowRevision"}, {403, ".ResourceWindowRevision"}, {403, ".validateAuthorityStamp"},
	} {
		status, check := change.status, change.check
		r := f.documentRequest(t, keys)
		seen, changed := false, false
		ctx := store.WithSQLStatementObserver(p.literalRequest(f.viewer, nil, nil).Context(), func(q string) {
			if resourceSQLGroup(q) == "projectionSizes" {
				seen = true
			}
			if changed && status == 403 && calledFrom(".BeginDocumentRead") && !calledFrom(".validateAuthorityStamp") {
				t.Fatal("document selection restarted after authority changed")
			}
			if !seen || changed || !calledFrom(check) {
				return
			}
			changed = true
			if status == 409 {
				if _, err := f.db.Exec("UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'", f.data.Workspace.URLKey); err != nil {
					t.Fatal(err)
				}
			} else if err := f.repository.SuspendMember(t.Context(), f.data.Workspace.ID, f.viewer.ID); err != nil {
				t.Fatal(err)
			}
		})
		r, closeReads := beginRequestResourceReads(r.WithContext(ctx))
		w := httptest.NewRecorder()
		f.service.syncBatch(w, r)
		closeReads()
		if !changed || w.Code != status || bytes.Contains(w.Body.Bytes(), []byte(`"items"`)) {
			t.Fatalf("delivery change=%v HTTP %d, want %d without items", changed, w.Code, status)
		}
		if check == ".ResourceWindowRevision" {
			if status == 403 {
				if err := f.repository.ResumeMember(t.Context(), f.data.Workspace.ID, f.viewer.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.repository.RefreshInstalledMetadataSource(t.Context(), f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestProjectAddressCandidates(t *testing.T) {
	useProductionAggregateLookups(t)
	const current = "current-abcdefabcdef"
	f := seedReferenceRows(t, 12, 102, 4, referenceSeedOptions{afterProjects: func(d *domain.Bootstrap) {
		seedBatchResources(d)
		d.Teams = append(d.Teams, domain.Team{ID: "private-address", Key: "PVT", Name: "Private", Private: true})
		d.TeamSettings["private-address"] = domain.TeamSettings{TeamID: "private-address", Access: "private"}
		d.Projects[0].TeamIDs = []string{"private-address"}
		d.Projects[0].PreviousSlugIDs = append(d.Projects[0].PreviousSlugIDs, "private-only")
		for i := range 100 {
			d.Projects[i].PreviousSlugIDs = append(d.Projects[i].PreviousSlugIDs, current, "former-abcdefabcdef")
		}
		d.Projects[99].SlugID, d.Projects[100].SlugID = current, current
	}})
	rec := resourceRecorder(t)
	before := f.resourceState(t)
	for _, tc := range []struct {
		ref, id    string
		candidates int
	}{
		{"single-address", "reference-project-0101", 1},
		{"shared-address", "reference-project-0001", 101},
		{"former-abcdefabcdef", "reference-project-0099", 101},
		{current, "reference-project-0099", 101},
		{"private-only", "", 1},
		{"missing-address", "", 0},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			path := "/api/projects/" + tc.ref
			r := scaleSmallReadRequest(f.scalePlatformFixture, path)
			r.Header.Set("X-Request-ID", "project-address-comparison")
			w, count, _ := f.readResources(t, rec, r.Clone(r.Context()), true)
			want := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(want, r)
			if w.Code != want.Code || !bytes.Equal(w.Body.Bytes(), want.Body.Bytes()) {
				t.Fatalf("SQL and installed responses differ: %d vs %d", w.Code, want.Code)
			}
			if tc.id != "" {
				single := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(single, scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/"+tc.id))
				if single.Code != 200 || !bytes.Equal(single.Body.Bytes(), w.Body.Bytes()) {
					t.Fatalf("address result differs from direct project %s", tc.id)
				}
				var p domain.Project
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.ID != tc.id {
					t.Fatalf("HTTP %d selected %q", w.Code, p.ID)
				}
			} else if w.Code != 404 && w.Code != 403 {
				t.Fatalf("unexpected status %d", w.Code)
			}
			pages := (tc.candidates + store.MetadataRecordBatchMaxKeys - 1) / store.MetadataRecordBatchMaxKeys
			if count.candidates != tc.candidates || count.statements["candidateTeams"] != pages || count.statements["teamSizes"] != pages {
				t.Errorf("want %d candidates in %d pages, got %v", tc.candidates, pages, count)
			}
		})
	}
	if !reflect.DeepEqual(before, f.resourceState(t)) {
		t.Fatal("project reads changed records, versions, history, counts or events")
	}

	// Revoke membership after the SQL handoff and before the handler delivers it.
	p := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	ctx := context.WithValue(p.literalRequest(f.viewer, nil, nil).Context(), legacyPointRouteKey{}, true)
	r := scaleSmallReadRequest(f.scalePlatformFixture, "/api/projects/shared-address").WithContext(ctx)
	r, closeReads := beginRequestResourceReads(r)
	defer closeReads()
	result := f.service.requestResourceRead(r, f.data.Workspace.URLKey, f.viewer.ID)
	if result.err != nil || !result.allowed || len(result.data.Projects) != 1 {
		t.Fatalf("project handoff: %v", result.err)
	}
	if err := f.repository.SuspendMember(t.Context(), f.data.Workspace.ID, f.viewer.ID); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	f.service.getProjectRecord(w, r)
	if w.Code != 403 || strings.Contains(w.Body.String(), "reference-project-") {
		t.Fatalf("project delivery after revocation: HTTP %d", w.Code)
	}
}
