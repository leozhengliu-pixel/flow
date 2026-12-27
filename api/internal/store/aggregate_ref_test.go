package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

// aggregateRefImage holds 2,000 projects with IDs the prefix table does not
// know (an imported workspace's), a document, two duplicate keys and an
// import job with its rows.
func aggregateRefImage() domain.Bootstrap {
	data := domain.Bootstrap{
		Documents:  []domain.Document{{ID: "doc-imported-1", Title: "Imported document"}},
		ImportJobs: []domain.ImportJob{{ID: "import-job-1", Status: "running", Rows: []map[string]string{{"title": "row"}}}},
	}
	for i := range 2000 {
		data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("imported-project-%04d", i), Name: "Imported"})
	}
	// A second record with the first project's key: the first one wins.
	data.Projects = append(data.Projects, domain.Project{ID: "imported-project-0000", Name: "Duplicate"})
	return data
}

// TestTypedAggregateResolutionByKey: a typed reference finds the record the
// legacy resolution finds, in its own collection only. An ID without a known
// prefix took the legacy whole-image search (every collection, every
// project); the typed lookup searches nothing and, once the frame's ID index
// exists, compares one record.
func TestTypedAggregateResolutionByKey(t *testing.T) {
	before := aggregateRefImage()
	after := cloneBootstrap(before)
	after.Projects[1500].Name = "Renamed"
	after.Documents = nil
	for _, mode := range []string{"stored-frame", "native-overlay"} {
		t.Run(mode, func(t *testing.T) {
			left, right, release := aggregateImages(t, before, after, mode)
			defer release()
			// This test compares with the legacy resolution itself; the
			// external reference differs from it on purpose.
			stopCheck := CheckAggregateRefsForTesting(func(string) {})
			defer stopCheck()
			for _, ref := range []RecordKey{
				{Kind: "projects", ID: "imported-project-1500"},
				{Kind: "projects", ID: "imported-project-0000"},
				{Kind: "projects", ID: "imported-project-missing"},
				{Kind: "documents", ID: "doc-imported-1"},
				{Kind: "importJobs", ID: "import-job-1"},
				{Kind: aggregateExternal, ID: "imported-project-1500"},
			} {
				for _, image := range []metadataAggregateImage{left, right} {
					typed, err := metadataAggregateResolveRef(t.Context(), image, ref)
					if err != nil {
						t.Fatal(err)
					}
					got, err := metadataAggregateJSONNode(t.Context(), typed, 1<<20)
					if err != nil {
						t.Fatal(err)
					}
					var want any
					if ref.Kind != aggregateExternal {
						want, err = metadataAggregateJSONValue(t.Context(), image, ref.ID, 1<<20)
						if err != nil {
							t.Fatal(err)
						}
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%+v: typed %v, legacy %v", ref, got, want)
					}
				}
			}
			// Work: the first lookup in a stored frame builds its ID
			// index; later lookups compare one record and search no image.
			ref := RecordKey{Kind: "projects", ID: "imported-project-1999"}
			if _, err := metadataAggregateResolveRef(t.Context(), left, ref); err != nil {
				t.Fatal(err)
			}
			counts := CountAggregateResolutionForTesting()
			found, err := metadataAggregateResolveRef(t.Context(), left, ref)
			if err != nil || found == nil {
				t.Fatalf("typed lookup: %v %v", found, err)
			}
			if got := counts(); got.ImageSearches != 0 || got.RecordReads > 1 {
				t.Fatalf("typed lookup work: %+v", got)
			}
			counts = CountAggregateResolutionForTesting()
			if _, err := metadataAggregateResolve(t.Context(), left, ref.ID); err != nil {
				t.Fatal(err)
			}
			if got := counts(); got.ImageSearches != 1 || got.RecordReads < 2000 {
				t.Fatalf("legacy lookup of an unknown prefix no longer searches the image: %+v", got)
			}
		})
	}
}

// TestTypedAggregateScopedPoint: a declared point resolves from the
// callback's selection without reading the stored collection.
func TestTypedAggregateScopedPoint(t *testing.T) {
	before := aggregateRefImage()
	source, err := captureMetadataLogicalSource(t.Context(), before, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "imported-project-1200"}}}
	selected := domain.Bootstrap{Projects: []domain.Project{{ID: "imported-project-1200", Name: "Selected"}}}
	image := metadataAggregateImage{Source: source, Selected: &selected, Scope: scope}
	ref := eventAggregateRef("project.updated", "imported-project-1200")
	if ref != (RecordKey{Kind: "projects", ID: "imported-project-1200"}) {
		t.Fatalf("scoped reference %+v", ref)
	}
	counts := CountAggregateResolutionForTesting()
	found, err := metadataAggregateResolveRef(t.Context(), image, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got := counts(); got.ImageSearches != 0 || got.RecordReads != 1 {
		t.Fatalf("scoped point work: %+v", got)
	}
	value, err := metadataAggregateJSONNode(t.Context(), found, 1<<20)
	if err != nil || value.(map[string]any)["name"] != "Selected" {
		t.Fatalf("scoped point resolved %v, %v", value, err)
	}
	// A deleted point is a tombstone: no entity.
	image.Selected = &domain.Bootstrap{Projects: []domain.Project{}}
	if found, err := metadataAggregateResolveRef(t.Context(), image, ref); err != nil || found != nil {
		t.Fatalf("deleted point resolved %v, %v", found, err)
	}
}

// TestTypedNativeAggregateEntity: the native writers' lookup by reference
// returns nativeAggregateEntity's value for the record, with its output
// rules (import rows dropped, project progress omitted).
func TestTypedNativeAggregateEntity(t *testing.T) {
	data := aggregateRefImage()
	for _, ref := range []RecordKey{
		{Kind: "projects", ID: "imported-project-0000"},
		{Kind: "projects", ID: "imported-project-1999"},
		{Kind: "importJobs", ID: "import-job-1"},
		{Kind: "documents", ID: "doc-imported-1"},
		{Kind: "documents", ID: "missing"},
	} {
		got, _ := json.Marshal(aggregateJSONValueRef(data, ref))
		want, _ := json.Marshal(aggregateJSONValue(data, ref.ID))
		if !bytes.Equal(got, want) {
			t.Fatalf("%+v: typed %s, legacy %s", ref, got, want)
		}
	}
	counts := CountAggregateResolutionForTesting()
	stop := CheckAggregateRefsForTesting(func(string) {})
	defer stop()
	if nativeAggregateEntityRef(data, RecordKey{Kind: aggregateExternal, ID: "imported-project-0000"}) != nil {
		t.Fatal("an external aggregate resolved to a record")
	}
	stop()
	_ = nativeAggregateEntityRef(data, RecordKey{Kind: "documents", ID: "doc-imported-1"})
	if got := counts(); got.ImageSearches != 0 || got.RecordReads != 1 {
		t.Fatalf("native typed lookup work: %+v", got)
	}
}

func TestTypedAggregateSuggestionWriters(t *testing.T) {
	const event = "issue.suggestions_generated"
	for _, id := range []string{"heuristic-triage", "issue_42"} {
		data := domain.Bootstrap{Issues: []domain.Issue{{ID: id, Title: "Review"}}}
		ref := eventAggregateRef(event, id)
		got, ok := nativeAggregateEntityRef(data, ref).(domain.Issue)
		if !ok || got.ID != id {
			t.Errorf("single-issue suggestion lost its entity: %+v", ref)
		}
	}
	if ref := eventAggregateRef(event, "issue_suggestions_batch"); ref.Kind != aggregateExternal {
		t.Errorf("batch resolved as a record: %+v", ref)
	}
	var mismatch string
	checkAggregateRef(RecordKey{Kind: aggregateExternal, ID: "provider"}, func() (any, any, any) {
		return nil, "unexpected entity", nil
	}, func(diff string) { mismatch = diff })
	if mismatch == "" {
		t.Error("external reference hid a changed publication")
	}
}

func TestManagedWebhookBatchPublication(t *testing.T) {
	const event, id = "webhook.updated", "application_webhooks"
	ctx := t.Context()
	payload := json.RawMessage(`{"managed":true}`)
	before := domain.Bootstrap{Webhooks: []domain.Webhook{{ID: "webhook_app_42", Name: "Before", ManagedBy: "application"}}}
	after := cloneBootstrap(before)
	after.Webhooks[0].Name = "After"
	left, right, release := aggregateImages(t, before, after, "stored-frame")
	defer release()
	probe := &SQLiteStore{metadataResidency: newMetadataResidency()}

	// Use the untyped resolver directly so the comparison cannot pick up
	// the event's new kind. Count only the writer's own lookups.
	useProductionAggregateLookups(t)
	counts := CountAggregateResolutionForTesting()
	want, err := probe.prepareMetadataAggregateOutputs(ctx, left, right, RecordKey{ID: id}, true, payload, event, true)
	if err != nil {
		t.Fatal(err)
	}
	defer want.Close()
	if got := counts(); got.ImageSearches != 2 {
		t.Fatalf("legacy before and after lookups: %+v", got)
	}
	counts = CountAggregateResolutionForTesting()
	ref := eventAggregateRef(event, id)
	got, err := probe.prepareMetadataAggregatePublication(ctx, left, right, ref, true, payload, event)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	previous := aggregatePreviousValuesRef(before, after, ref)
	realtime := enrichRealtimePayload(payload, aggregateJSONValueRef(after, ref), event)
	if work := counts(); work != (AggregateResolutionCounts{}) || ref != (RecordKey{Kind: aggregateExternal, ID: id}) {
		t.Errorf("managed batch reference %+v, work %+v", ref, work)
	}
	hook := func(previous, snapshot json.RawMessage) domain.DomainEvent {
		return webhookEvent(ctx, domain.DomainEvent{Type: event, AggregateID: id, Payload: payload, PreviousValues: previous}, snapshot)
	}
	legacy := hook(want.PreviousValues, want.RealtimePayload)
	if !reflect.DeepEqual(hook(got.PreviousValues, got.RealtimePayload), legacy) || !reflect.DeepEqual(hook(previous, realtime), legacy) {
		t.Fatal("managed batch changed the event, previous values or realtime snapshot")
	}
}

func TestTypedAggregateCheckSpoolAccounting(t *testing.T) {
	source, err := captureMetadataLogicalSource(t.Context(), aggregateRefImage(), copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	image := metadataAggregateImage{Source: source}
	count := CountMetadataReadsForTesting()
	before := count().SpoolReads
	checks := AggregateCheckSpoolReadsForTesting()
	reported := false
	checkAggregateRef(RecordKey{Kind: aggregateExternal, ID: "unknown-id"}, func() (any, any, any) {
		_, err := metadataAggregateResolve(t.Context(), image, "unknown-id")
		if err != nil {
			t.Fatal(err)
		}
		return nil, nil, nil
	}, func(diff string) { reported = diff == "" })
	extra := AggregateCheckSpoolReadsForTesting() - checks
	if !reported || extra <= 0 || count().SpoolReads-before != extra {
		t.Fatalf("reported=%v reads=%d check reads=%d", reported, count().SpoolReads-before, extra)
	}
	if _, err := metadataAggregateResolve(t.Context(), image, "unknown-id"); err != nil {
		t.Fatal(err)
	}
	if count().SpoolReads-before <= extra || AggregateCheckSpoolReadsForTesting()-checks != extra {
		t.Fatal("normal lookup was charged to the test comparison")
	}
}
