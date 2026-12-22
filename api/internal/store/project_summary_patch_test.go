package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestProjectScopedSummaryByteRanges(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{}`, `{"summary":"S","updatedAt":"T"}`},
		{` {"nested":{"summary":0} } `, ` {"nested":{"summary":0} ,"summary":"S","updatedAt":"T"} `},
		{`{"updatedAt":0, "extra":-0, "summary" : "首"  }`, `{"updatedAt":"T", "extra":-0, "summary" : "S"  }`},
		{`{"s\u0075mmary":"old"}`, `{"s\u0075mmary":"S","updatedAt":"T"}`},
		{`{"updatedAt":null}`, `{"updatedAt":"T","summary":"S"}`},
	} {
		spans, err := summaryReplacements(t.Context(), []byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		var start int64
		for _, r := range spans {
			out.WriteString(tc.raw[start:r.offset])
			out.WriteString(r.prefix)
			out.WriteString(map[string]string{"summary": `"S"`, "updatedAt": `"T"`}[r.field])
			start = r.offset + r.size
		}
		out.WriteString(tc.raw[start:])
		if out.String() != tc.want {
			t.Fatalf("got %q, want %q", out.String(), tc.want)
		}
	}
	for _, raw := range []string{`{"summary":0,"s\u0075mmary":1}`, `{"Summary":"alias"}`, `{"updatedAt":1,"updatedAt":2}`, `{"updatedat":null}`, `{}[]`, `{"trailing":1,}`, "{\"x\":\"\xff\"}"} {
		if _, err := summaryReplacements(t.Context(), []byte(raw)); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := summaryReplacements(ctx, []byte("{}")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
