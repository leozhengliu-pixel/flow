package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func projectSplitExactTestPart(raw string) legacySessionJSONPart {
	const prefix = "unrelated prefix"
	return legacySessionJSONPart{input: strings.NewReader(prefix + raw + "extra"), start: int64(len(prefix)), size: int64(len(raw))}
}

const exactParentRequired = `"id":"p","teamIds":null,"comments":[],"descriptionRevisions":null,"milestones":[]`

func TestProjectSplitExactParentFields(t *testing.T) {
	p := domain.Project{ID: "p", ProgressHistoryCompact: true, InProgressScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 42}}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := projectSplitExactParentFields(t.Context(), projectSplitExactTestPart(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"id", "teamIds", "comments", "descriptionRevisions", "milestones", "inProgressScopeHistory", "_flowProgressCompact"} {
		if fields[name].size == 0 {
			t.Fatalf("missing field %s", name)
		}
	}
	for _, missing := range strings.Split(exactParentRequired, ",") {
		rest := strings.Replace(exactParentRequired, missing, "", 1)
		rest = strings.Trim(strings.Replace(rest, ",,", ",", 1), ",")
		if got, err := projectSplitExactParentFields(t.Context(), projectSplitExactTestPart("{"+rest+"}")); !errors.Is(err, errProjectSplitMismatch) || got != nil {
			t.Fatalf("accepted parent without %s: %v", missing, err)
		}
	}
}

func TestProjectSplitExactParentSpelling(t *testing.T) {
	var escaped strings.Builder
	for _, r := range "inProgressScopeHistory" {
		fmt.Fprintf(&escaped, `\u%04x`, r)
	}
	for _, extra := range []string{
		`"id":"p"`, `"teamIds":[]`, `"comments":null`,
		`"summary":"one","summary":"two"`, `"TEAMIDS":[]`, `"teamIdſ":[]`,
		`"\u0073ummary":"alias"`, `"progre\u017fsHistory":[]`,
		`"inProgressScopeHistory":[],"` + escaped.String() + `":null`,
		`"` + escaped.String() + `":[]`, `"i` + escaped.String()[6:] + `":[]`,
		`"_futureShape":{}`, `"` + strings.Repeat("x", metadataRecordChunkBytes+1) + `":true`,
		"\"summary\":\"\xff\"", `"name":1} {`,
	} {
		input := projectSplitExactTestPart("{" + exactParentRequired + "," + extra + "}")
		if got, err := projectSplitExactParentFields(t.Context(), input); !errors.Is(err, errProjectSplitMismatch) || got != nil {
			t.Fatalf("accepted %.150q: %v", extra, err)
		}
	}
}

type exactParentReader struct {
	io.ReaderAt
	largest int
	cancel  context.CancelFunc
}

func (r *exactParentReader) ReadAt(p []byte, off int64) (int, error) {
	r.largest = max(r.largest, len(p))
	if r.cancel != nil && off >= metadataRecordChunkBytes {
		r.cancel()
	}
	return r.ReaderAt.ReadAt(p, off)
}

func TestProjectSplitExactParentStream(t *testing.T) {
	raw := ` {"description":"` + strings.Repeat("汉", metadataRecordChunkBytes*3) + `",`
	raw += strings.Repeat(" ", metadataRecordChunkBytes-len(raw)%metadataRecordChunkBytes-4)
	raw += `"inProgressScopeHistory" : [ {"nested":"\u005a"} ],` + exactParentRequired + "} \n"
	input := projectSplitExactTestPart(raw)
	r := &exactParentReader{ReaderAt: input.input}
	input.input = r
	fields, err := projectSplitExactParentFields(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	part := fields["inProgressScopeHistory"]
	if part.input != r || part.start != input.start+int64(strings.Index(raw, "[ {")) || r.largest > metadataRecordChunkBytes {
		t.Fatalf("offset=%d largest read=%d", part.start, r.largest)
	}
	value, err := io.ReadAll(part.reader())
	if err != nil || string(value) != `[ {"nested":"\u005a"} ]` {
		t.Fatalf("value=%q err=%v", value, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.cancel = cancel
	if got, err := projectSplitExactParentFields(ctx, input); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancel: %v", err)
	}
	for _, bad := range []legacySessionJSONPart{
		{}, {input: r, start: -1, size: 2}, {input: r, start: math.MaxInt64, size: 2},
		{input: r, start: input.start, size: input.size - 3}, {input: r, start: input.start, size: input.size + 1},
		{input: r, start: input.start, size: metadataLogicalFrameBytes + 1},
		{input: strings.NewReader(raw), size: int64(len(raw)) + 1},
	} {
		if got, err := projectSplitExactParentFields(t.Context(), bad); err == nil || got != nil {
			t.Fatalf("accepted start=%d size=%d", bad.start, bad.size)
		}
	}
}

func TestProjectSplitExactParentShape(t *testing.T) {
	for i := range 3 {
		values := [3]string{"null", "[ ]", `[{"id":"a"},{"id":"b"}]`}
		raw := fmt.Sprintf(`{"id":"p","teamIds":[],"comments": %s,"descriptionRevisions": %s,"milestones": %s}`, values[i], values[(i+1)%3], values[(i+2)%3])
		ctx := t.Context()
		fields, err := projectSplitExactParentFields(ctx, projectSplitExactTestPart(raw))
		if err != nil {
			t.Fatal(err)
		}
		l := &largeProjectBackfill{owner: &ResourceRead{store: &SQLiteStore{}}}
		defer l.close()
		remaining := uint64(4 << 20)
		parts := make(map[string][]legacySessionJSONPart)
		for name, kind := range map[string]string{"comments": projectCommentKind, "descriptionRevisions": projectRevisionKind, "milestones": projectMilestoneField} {
			parts[kind], err = l.indexParts(ctx, fields[name], 256, &remaining)
			if err != nil {
				t.Fatal(err)
			}
		}
		shape, err := projectSplitExactParentShape(ctx, fields, parts)
		counts := [3]int{0, 0, 2}
		want := projectSplitParentShape{
			projectSplitContentShape: projectSplitContentShape{comments: counts[i], commentsNil: i == 0, revisions: counts[(i+1)%3], revisionsNil: i == 2},
			milestones:               counts[(i+2)%3], milestonesNil: i == 1,
		}
		if err != nil || shape != want {
			t.Fatalf("want %+v got %+v err=%v", want, shape, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := projectSplitExactParentShape(canceled, fields, parts); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		parts[projectCommentKind] = []legacySessionJSONPart{{}}
		fields["comments"] = projectSplitExactTestPart("null")
		if _, err := projectSplitExactParentShape(ctx, fields, parts); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatal("null with entries", err)
		}
		delete(parts, projectCommentKind)
		if _, err := projectSplitExactParentShape(ctx, fields, parts); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatal("missing index", err)
		}
	}
}
