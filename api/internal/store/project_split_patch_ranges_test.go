package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestProjectSplitPatchRanges(t *testing.T) {
	for _, tc := range []struct {
		name, before, want string
	}{
		{"empty", `{}`, `{"resources":[],"updatedAt":"new"}`},
		{"empty with whitespace", " \t{  }\n", " \t{  \"resources\":[],\"updatedAt\":\"new\"}\n"},
		{"missing both", `{"id":"项目" }`, `{"id":"项目" ,"resources":[],"updatedAt":"new"}`},
		{"missing resources", `{"updatedAt":null}`, `{"updatedAt":"new","resources":[]}`},
		{"missing updatedAt", `{"resources" : [1,2] }`, `{"resources" : [] ,"updatedAt":"new"}`},
		{"reversed", `{"更新":"😃","updatedAt": "then" , "resources":null}`, `{"更新":"😃","updatedAt": "new" , "resources":[]}`},
		{"escaped keys", `{"\u0072esources":[{"id":1}],"updated\u0041t":0}`, `{"\u0072esources":[],"updated\u0041t":"new"}`},
		{"longest target key", `{"\u0072\u0065\u0073\u006f\u0075\u0072\u0063\u0065\u0073":null}`, `{"\u0072\u0065\u0073\u006f\u0075\u0072\u0063\u0065\u0073":[],"updatedAt":"new"}`},
		{"untouched bytes", `{"resources":[{"x":"\"}"}], "progressHistory":[-0,1e+9,9007199254740993],"scopeHistory":[],"completedScopeHistory":null,"updatedAt":null}`, `{"resources":[], "progressHistory":[-0,1e+9,9007199254740993],"scopeHistory":[],"completedScopeHistory":null,"updatedAt":"new"}`},
		{"nested only", `{"x":[{"resources":2,"updatedAt":1}]}`, `{"x":[{"resources":2,"updatedAt":1}],"resources":[],"updatedAt":"new"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := iotest.OneByteReader(strings.NewReader(tc.before))
			plan, err := projectSplitPatchRanges(t.Context(), input, int64(len(tc.before)))
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			var pos int64
			for _, span := range plan {
				if span.offset < pos || span.size < 0 || span.offset+span.size > int64(len(tc.before)) {
					t.Fatalf("invalid plan: %+v", plan)
				}
				out.WriteString(tc.before[pos:span.offset])
				out.WriteString(span.prefix)
				switch span.field {
				case "resources":
					out.WriteString("[]")
				case "updatedAt":
					out.WriteString(`"new"`)
				default:
					t.Fatalf("unexpected field %q", span.field)
				}
				pos = span.offset + span.size
			}
			out.WriteString(tc.before[pos:])
			if out.String() != tc.want || !json.Valid([]byte(out.String())) {
				t.Fatalf("plan %+v produced %q, want %q", plan, out.String(), tc.want)
			}
		})
	}
}

func TestProjectSplitPatchRangesRejectsAmbiguity(t *testing.T) {
	for _, raw := range []string{
		`{"resources":null,"resources":[]}`, `{"updatedAt":1,"\u0075pdatedAt":2}`,
		`{"Resources":[]}`, `{"UPDATEDAT":1}`, `{"re\u017fources":1}`, `{"updatedAt":1,"updatedat":1}`,
		`[]`, `null`, `{}{}`, `{"x":1,}`, `{"resources":[}`, `{"updatedAt":1 "resources":[]}`,
		"{\"a\xff\":1}", "{\"resources\":[],\"later\":\"\xc0\x80\"}", "{\"updatedAt\":1}\xff",
	} {
		plan, err := projectSplitPatchRanges(t.Context(), strings.NewReader(raw), int64(len(raw)))
		if err == nil || plan != [2]projectSplitPatchRange{} {
			t.Fatalf("accepted %q: %+v %v", raw, plan, err)
		}
	}
}

func TestProjectSplitPatchRangesStream(t *testing.T) {
	// A non-target key crosses the scanner window and a non-ASCII body
	// crosses many UTF-8 validation windows. Offsets count original bytes.
	prefix := `{"` + strings.Repeat("z", metadataRecordChunkBytes+1) + `":"`
	prefix += strings.Repeat("汉", 5*metadataRecordChunkBytes) + `","resources":`
	raw := prefix + `[1],"updatedAt":"x"}`
	n := int64(len(raw))
	plan, err := projectSplitPatchRanges(t.Context(), strings.NewReader(raw), n)
	if err != nil || plan[0].offset != int64(len(prefix)) || plan[0].size != 3 || plan[1].offset != n-4 || plan[1].size != 3 {
		t.Fatalf("plan %+v err=%v", plan, err)
	}
	for _, size := range []int64{0, n - 1, n + 1, metadataLogicalFrameBytes + 1} {
		if _, err := projectSplitPatchRanges(t.Context(), strings.NewReader(raw), size); err == nil {
			t.Fatalf("accepted size %d", size)
		}
	}
	fail := errors.New("source failed")
	input := io.MultiReader(strings.NewReader(raw), iotest.ErrReader(fail))
	if _, err := projectSplitPatchRanges(t.Context(), input, n); !errors.Is(err, fail) {
		t.Fatalf("lost read failure: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := projectSplitPatchRanges(ctx, strings.NewReader(raw), n); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}
