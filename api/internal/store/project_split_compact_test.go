package store

import (
	"bytes"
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

func TestProjectSplitCompactMarker(t *testing.T) {
	ctx := t.Context()
	const marker = `"_flowProjectSplit":"v1:00000000ffffffff00000000260000000000000000"`
	const prefix = `{"id":"p","teamIds":null,`
	const valid = prefix + marker + "}"
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		index, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(valid), "p", phase)
		if err != nil || !index.compact || index.marker.mask != 38 || !index.marker.shape.revisionsNil || index.marker.shape.commentsNil || index.marker.shape.milestonesNil {
			t.Fatalf("index=%+v err=%v", index, err)
		}
	}
	old := "{" + exactParentRequired + "}"
	if index, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(old), "p", projectSplitCompact); err != nil || index.compact {
		t.Fatal(index, err)
	}
	if _, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(old), "p", projectSplitComplete); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatal(err)
	}
	for _, raw := range []string{
		prefix + marker + "," + marker + "}", prefix + marker + `,"comments":[]}`,
		prefix + marker + `,"scopeHistory":null}`, prefix + marker + `,"_flowProgressCompact":false}`,
		prefix + marker + `,"descriptionOmitted":true}`, prefix + marker + `,"Id":"p"}`,
		prefix + marker + `,"\u0069d":"p"}`, prefix + marker + `,"id":"p"}`, prefix + marker + `,"future":null}`,
		strings.Replace(valid, "v1:", "v2:", 1), strings.Replace(valid, "26", "40", 1),
		strings.Replace(valid, "26", "2", 1), strings.Replace(valid, "ffffffff", "FFFFFFFE", 1),
		strings.Replace(valid, "ffffffff", "fffffffe", 1), strings.Replace(valid, "ffffffff", "FFFFFFFF", 1),
		strings.Replace(valid, "ffffffff", "xxxx0000", 1), strings.Replace(valid, "teamIds", "teamIDs", 1),
		strings.Replace(valid, `"p"`, `"other"`, 1), valid + "{}", valid[:len(valid)-3], valid + "\xff",
	} {
		if _, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(raw), "p", projectSplitCompact); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	if _, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(valid), "p", projectSplitReadRows); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatal(err)
	}
	for _, bad := range []projectSplitCompactMarker{
		{mask: 64}, {shape: projectSplitParentShape{milestones: -1}},
		{shape: projectSplitParentShape{milestones: 1, milestonesNil: true}},
	} {
		if _, err := bad.wire(); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatal(err)
		}
	}
}

func TestProjectSplitCompactBounded(t *testing.T) {
	ctx := t.Context()
	ordinary := `"id":"p","teamIds":[],"position" : -0,"summary":"\u003c","description":"` + strings.Repeat("中", metadataRecordChunkBytes) + `"`
	var size int
	for _, n := range []int{0, 1, 1000} {
		comments := "null"
		if n > 0 {
			comments = "[" + strings.Repeat(`{"id":"c"},`, n-1) + `{"id":"z"}]`
		}
		p := projectSplitExactTestPart("{" + ordinary + `,"comments":` + comments + `,"milestones":[],"descriptionRevisions":[]}`)
		index, err := projectSplitCompactHeader(ctx, p, "p", projectSplitCompact)
		if err != nil {
			t.Fatal(err)
		}
		m := projectSplitCompactMarker{}
		m.shape.comments, m.shape.commentsNil = n, n == 0
		var dst bytes.Buffer
		writer := projectSplitCompactWriter{ctx: ctx, out: &dst}
		if err := writer.compact(index, m); err != nil {
			t.Fatal(err)
		}
		if size == 0 {
			size = dst.Len()
		}
		if dst.Len() != size || !strings.HasPrefix(dst.String(), "{"+ordinary+",") {
			t.Fatalf("count=%d length=%d expected=%d", n, dst.Len(), size)
		}
		reparsed, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(dst.String()), "p", projectSplitComplete)
		if err != nil || reparsed.marker != m {
			t.Fatalf("count=%d: %+v %v", n, reparsed, err)
		}
	}
	w := projectSplitCompactWriter{ctx: ctx, out: io.Discard, written: metadataLogicalFrameBytes - 1}
	if err := w.text("ab"); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	w.ctx = canceled
	if err := w.text("a"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := projectSplitCompactHeader(canceled, projectSplitExactTestPart("{}"), "p", projectSplitComplete); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// The test controls the phase and physical row directly. No production
// reader may set the phase as a side effect of decoding a project.
func TestProjectSplitCompactRoundTrip(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "p", TeamIDs: []string{"t"}, Position: math.Copysign(0, -1),
		Comments:             []domain.Comment{{ID: "z", Body: "before"}, {ID: "a", Body: "after"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "one"}, {ID: "two"}},
		Milestones:           []domain.ProjectMilestone{{ID: "m", ProjectID: "p"}},
		ProgressHistory:      []domain.ProjectProgressHistoryPoint{{Value: math.Copysign(0, -1)}},
	}
	empty := domain.Project{ID: "q", Comments: []domain.Comment{}, Milestones: nil, DescriptionRevisions: []domain.ProjectDescriptionRevision{}}
	f := verifiedProjectFixture(t, p, empty)
	w := f.data.Workspace
	put := func(id string, raw []byte, phase int) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", phase, w.ID); err != nil {
			t.Fatal(err)
		}
		journalScalePut(t, tx, w.URLKey, "projects", id, json.RawMessage(raw))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	transcode := func(id string, compact bool, phase int) ([]byte, error) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		r := &ResourceRead{store: f.SQLiteStore}
		defer r.Close()
		var out bytes.Buffer
		if compact {
			err = r.writeCompactProject(ctx, tx, w.URLKey, id, &out)
		} else {
			err = r.writeExpandedProject(ctx, tx, w.URLKey, id, phase, &out)
		}
		return out.Bytes(), err
	}
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	var compactP []byte
	for _, project := range []domain.Project{p, empty} {
		id := project.ID
		original, err := json.Marshal(project)
		if err != nil {
			t.Fatal(err)
		}
		original = append(original[:len(original)-1], []byte(`,"scopeHistory":null,"_flowProgressCompact":false}`)...)
		put(id, original, projectSplitCompact)
		head := scaleHead(t, f)
		mixed, err := transcode(id, false, projectSplitCompact)
		if err != nil || !bytes.Equal(original, mixed) {
			t.Fatalf("mixed %s %v", id, err)
		}
		compact, err := transcode(id, true, projectSplitCompact)
		if err != nil || !bytes.Contains(compact, []byte(projectSplitCompactKey)) || bytes.Contains(compact, []byte(`"comments"`)) {
			t.Fatalf("compact %s %v", id, err)
		}
		if head != scaleHead(t, f) {
			t.Fatal("preparation wrote journal")
		}
		if id == p.ID {
			compactP = compact
			if !bytes.Contains(compact, []byte(`"position":-0`)) {
				t.Fatal("negative zero lost")
			}
			stale := bytes.Replace(original, []byte("before"), []byte("edited"), 1)
			put(id, stale, projectSplitCompact)
			if _, err := transcode(id, true, projectSplitCompact); !errors.Is(err, errProjectSplitMismatch) {
				t.Fatalf("stale accepted: %v", err)
			}
		}
		put(id, original, projectSplitComplete)
		if _, err := transcode(id, false, projectSplitComplete); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("old accepted in phase 5: %v", err)
		}
		for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
			put(id, compact, phase)
			expanded, err := transcode(id, false, phase)
			if err != nil {
				t.Fatalf("read %s phase %d: %v", id, phase, err)
			}
			if err := projectSplitExactJSON(ctx, owner, original, expanded); err != nil {
				t.Fatalf("round trip %s phase %d: %v\n%s\n%s", id, phase, err, original, expanded)
			}
		}
	}
	for _, tc := range []struct{ kind, key string }{
		{projectCommentKind, "a"}, {projectRevisionKind, "one"}, {projectProgressKind, projectProgressRowID(p.ID)},
	} {
		t.Run(fmt.Sprintf("missing_%s", tc.kind), func(t *testing.T) {
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, tc.kind, p.ID, tc.key); err != nil {
				t.Fatal(err)
			}
			r := &ResourceRead{store: f.SQLiteStore}
			defer r.Close()
			if err := r.writeExpandedProject(ctx, tx, w.URLKey, p.ID, projectSplitComplete, io.Discard); err == nil {
				t.Fatal("missing row accepted")
			}
		})
	}
	// The old progress bit cannot be cleared while the row has data.
	raw := bytes.Replace(compactP, []byte(`320000000000000000"`), []byte(`220000000000000000"`), 1)
	if bytes.Equal(raw, compactP) {
		t.Fatalf("missing mask in %s", compactP)
	}
	put(p.ID, raw, projectSplitComplete)
	if _, err := transcode(p.ID, false, projectSplitComplete); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("accepted hidden progress: %v", err)
	}
}

func TestProjectSplitCompactAuthority(t *testing.T) {
	ctx := t.Context()
	f := journalScaleDatabase(t)
	w := f.data.Workspace
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	// A workspace created after schema installation need not have a
	// phase row. Otherwise UPDATE matches nothing and the JOIN fails
	// before the team list is ever parsed, even for invalid test cases.
	if err := tx.ensureProjectSplitState(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	if state, err := queryProjectSplitState(ctx, tx, w.ID, ""); err != nil || state.phase != projectSplitComplete {
		t.Fatalf("authority fixture phase %+v: %v", state, err)
	}
	p := domain.Project{ID: "p"}
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &p); err != nil {
		t.Fatal(err)
	}
	const base = `{"id":"p","teamIds":%s,"_flowProjectSplit":"v1:000000000000000000000000000000000000000000"}`
	check := func(teams string, valid bool) {
		t.Helper()
		raw := json.RawMessage(fmt.Sprintf(base, teams))
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, raw)
		read := &ResourceRead{store: f.SQLiteStore}
		defer read.Close()
		var dst bytes.Buffer
		err := read.writeExpandedProject(ctx, tx, w.URLKey, p.ID, projectSplitComplete, &dst)
		if valid {
			if err != nil || !bytes.Contains(dst.Bytes(), []byte(`"teamIds":`+teams)) {
				t.Fatalf("teams %s: %s %v", teams, dst.Bytes(), err)
			}
		} else if !errors.Is(err, errProjectSplitMismatch) || dst.Len() != 0 {
			t.Fatalf("invalid teams %s: %s %v", teams, dst.Bytes(), err)
		}
	}
	// SQL JSON triggers can reject these code points before storage.
	for _, teams := range []string{`["t\u0000"]`, `["\ud800"]`} {
		raw := fmt.Sprintf(base, teams)
		if _, err := projectSplitCompactHeader(ctx, projectSplitExactTestPart(raw), p.ID, projectSplitComplete); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("invalid team %s: %v", teams, err)
		}
	}
	for _, raw := range []string{`"t"`, `{}`, `[null]`, `[""]`, `["t",0]`, `["` + strings.Repeat("x", 192) + `"]`} {
		check(raw, false)
	}
	for _, raw := range []string{"null", "[]", `["a","t"]`} {
		check(raw, true)
	}
	if f.dialect == "sqlite" {
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE workspace_metadata_records AS
			SELECT workspace_key,field,record_key,data FROM main.workspace_metadata_records
			WHERE workspace_key=? AND field='projects' AND record_key='p'`, w.URLKey); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO temp.workspace_metadata_records
			SELECT workspace_key,field,CAST(record_key AS BLOB),data FROM temp.workspace_metadata_records`); err != nil {
			t.Fatal(err)
		}
		read := &ResourceRead{store: f.SQLiteStore}
		defer read.Close()
		if err := read.writeExpandedProject(ctx, tx, w.URLKey, p.ID, projectSplitComplete, io.Discard); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("parent alias accepted: %v", err)
		}
	}
}
