package store

import (
	"encoding/json"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestProgressAdmissionKeys(t *testing.T) {
	type legacyPoint domain.ProjectProgressHistoryPoint
	typ := reflect.TypeFor[domain.ProjectProgressHistoryPoint]()
	if len(progressPointFields) != typ.NumField() {
		t.Fatal("point schema changed, review exact field coverage")
	}
	for key, field := range progressPointFields {
		var decoded string
		if err := json.Unmarshal([]byte(key), &decoded); err != nil {
			t.Fatal(err)
		}
		match, ok := resourceWindowJSONField(typ, decoded)
		if !ok || match.Type != field {
			t.Fatalf("field changed for %s", key)
		}
	}
	for _, raw := range []string{
		`{"date":null,"scopeCount":1,"value":3}`,
		`{"date":null,"DATE":null,"da\u0074e":null,"date":null,"other":[1,2]}`,
		`{"ſcopeCount":0,"value":1,"\u0076alue":2,"value":3}`,
		`{"value":null,"value":[],"date":{},"scopeCount":"x"}`,
		`{"value":`,
	} {
		got, err := resourceWindowTypedJSONWork(t.Context(), []byte(raw), typ)
		want, oldErr := resourceWindowTypedJSONWork(t.Context(), []byte(raw), reflect.TypeFor[legacyPoint]())
		if got != want || !reflect.DeepEqual(err, oldErr) {
			t.Fatalf("%s got %d, %v, want %d, %v", raw, got, err, want, oldErr)
		}
	}
}

func TestProgressAdmissionWork(t *testing.T) {
	ctx := t.Context()
	point := domain.ProjectProgressHistoryPoint{
		Value: 1, BacklogEstimate: 2, UnstartedEstimate: 3, StartedEstimate: 4,
		CompletedEstimate: 5, ScopeEstimate: 6, ScopeCount: 7,
		CompletedIssueCount: 8, StartedIssueCount: 9, CompletedEstimateToday: 10,
		CompletedIssueCountToday: 11, AddedEstimateToday: 12, AddedIssueCountToday: 13,
	}
	points := make([]domain.ProjectProgressHistoryPoint, 10)
	for i := range points {
		points[i] = point
	}
	raw, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	typ := reflect.TypeOf(points)
	var work uint64
	allocs := testing.AllocsPerRun(20, func() {
		work, err = resourceWindowTypedJSONWork(ctx, raw, typ)
		if err != nil {
			t.Fatal(err)
		}
	})
	if work == 0 || allocs >= 1000 {
		t.Fatalf("work %d, expected fewer than 1000 allocations, got %.0f", work, allocs)
	}
	t.Logf("bytes=%d work=%d allocs=%.0f", len(raw), work, allocs)
}
