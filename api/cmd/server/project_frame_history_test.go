package main

import (
	"flow/api/internal/domain"
	"flow/api/internal/store"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestProjectFrameHistoryCapacity(t *testing.T) {
	typ := reflect.TypeFor[domain.ProjectProgressHistoryPoint]()
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Name == "Date" && f.Type == reflect.TypeFor[time.Time]() {
			continue
		}
		switch f.Type.Kind() {
		case reflect.Int, reflect.Float64:
		default:
			t.Fatalf("check retained bytes for %s", f.Name)
		}
	}
	point := domain.ProjectProgressHistoryPoint{Date: time.Unix(123, 0).UTC(), Value: 12}
	series := make([]domain.ProjectProgressHistoryPoint, 30)
	for i := range series {
		series[i] = point
	}
	p := domain.Project{Description: strings.Repeat("d", 12000), IssueCountHistory: series, ScopeHistory: series, ProgressHistory: series}
	if _, ok := realtimeValueBytes(reflect.ValueOf(p), store.ProjectEventProofBytes, 0); ok {
		t.Fatal("fixture does not reach generic cutoff")
	}
	if !liveProjectFits(p) || len(p.ProgressHistory) != 30 || series[0] != point {
		t.Fatal("small history should fit intact")
	}
	if liveProjectFits(domain.Project{Description: strings.Repeat("x", store.ProjectEventProofBytes)}) {
		t.Fatal("oversized body")
	}
	huge := make([]domain.ProjectProgressHistoryPoint, 1, 600)
	for _, x := range []domain.Project{{IssueCountHistory: huge}, {ScopeHistory: huge}, {CompletedScopeHistory: huge}, {InProgressScopeHistory: huge}, {ProgressHistory: huge}} {
		if liveProjectFits(x) {
			t.Fatal("spare capacity ignored")
		}
	}
	p.IssueCountHistory[0].Date = point.Date.In(time.FixedZone("elsewhere", 3600))
	if liveProjectFits(p) {
		t.Fatal("non-UTC sample lost its conservative charge")
	}
}
