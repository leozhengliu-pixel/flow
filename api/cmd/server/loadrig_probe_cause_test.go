//go:build loadtest

package main

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestLoadRigProbeRefusal(t *testing.T) {
	for _, pair := range []string{
		"authorization projection_gate_busy",
		"metadata.work.admission work_budget",
		"write.work_wait work_budget",
		"write.lock_wait write_lock_busy",
		"cold.slot_wait cold_slot_busy",
		"mutation.lock_wait workspace_lock_busy",
		"mutation.commit database_busy",
		"mutation scratch_busy",
		"mutation deadline",
		"mutation other",
	} {
		h := http.Header{}
		h.Add("Server-Timing", "write-work;dur=1.50")
		h.Add("Server-Timing", "write-lock;dur=0.17, write-refused;desc="+strconv.Quote(pair))
		h.Add("Server-Timing", "queue;dur=0.14")
		stage, cause := loadRigProbeRefusal(h)
		if stage+" "+cause != pair {
			t.Fatalf("wrong classification for %s", pair)
		}
	}

	const valid = `write-refused;desc="mutation deadline"`
	for i, lines := range [][]string{
		nil,
		{"session;dur=10.00"},
		{`write-refused;desc="mutation unexpected"`},
		{`write-refused;desc="secret deadline"`},
		{`write-refused;desc="mutation.commit work_budget"`},
		{`write-refused;desc="mutation deadline`},
		{valid + ";unexpected=private"},
		{valid + "\r\nsecret"},
		{`other;desc="embedded, ` + valid + `, secret"`},
		{`write-refused;desc="mutation de\adline"`},
		{valid, valid},
		{valid, `write-refused;desc="write.work_wait work_budget"`},
		{valid + ", " + valid},
		{`write-refused;desc="unknown private"`, valid},
	} {
		h := http.Header{"Server-Timing": lines}
		if stage, cause := loadRigProbeRefusal(h); stage != "unknown" || cause != "unknown" {
			t.Fatalf("case %d accepted invalid timing", i)
		}
	}
}

func TestLoadRigProbePostDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		step       loadRigProbePost
		name, path string
		code       int
		body       string
	}{
		{probeProject, "project", "/api/projects", 503, "secret"},
		{probePrivateTeam, "private_team", "/api/workspaces/test-workspace/teams", 503, "secret"},
		{probeProgressIssue, "progress_issue", "/api/issue-records", 503, "secret"},
		{probeSearchIssue, "search_issue", "/api/issue-records", 503, "secret"},
		{probePrivateIssue, "private_issue", "/api/issue-records", 503, "secret"},
		{probeProgressIssue, "progress_issue", "/api/issue-records", 500, "secret"},
		{probeProgressIssue, "progress_issue", "/api/issue-records", 201, "invalid-json-secret"},
		{probeProgressIssue, "progress_issue", "/api/issue-records", 201, `{"id":"created"}`},
	} {
		calls := 0
		transport := loadRigSnapshotTransport{"replica": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Method != http.MethodPost || r.URL.RequestURI() != tc.path || r.Header.Get("X-Workspace-Key") != loadRigWorkspace {
				t.Fatal("probe setup changed its request")
			}
			w.Header().Add("Server-Timing", "session;dur=0.50")
			w.Header().Add("Server-Timing", `write-refused;desc="write.work_wait work_budget"`)
			w.Header().Set("X-Private", "secret")
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		})}
		d := &loadRigDriver{admin: &http.Client{Transport: transport}, bases: []string{"http://replica"}}
		var out struct{ ID string }
		got, ok := tc.step.send(t.Context(), d, map[string]string{"input": "secret"}, &out)
		wantOK := tc.code == 201 && strings.HasPrefix(tc.body, "{")
		if calls != 1 || ok != wantOK || ok && out.ID != "created" {
			t.Fatalf("unexpected outcome for %s HTTP %d", tc.name, tc.code)
		}
		prefix := ""
		if !wantOK {
			prefix = fmt.Sprintf("probe setup POST %s returned HTTP %d ", tc.path, tc.code)
		}
		stage, cause := "unknown", "unknown"
		if tc.code == 503 {
			stage, cause = "write.work_wait", "work_budget"
		}
		prefix += fmt.Sprintf("step=%s status=%d stage=%s cause=%s elapsed_ms=", tc.name, tc.code, stage, cause)
		ms, found := strings.CutPrefix(got, prefix)
		if _, err := strconv.ParseUint(ms, 10, 64); !found || err != nil {
			t.Fatalf("unexpected diagnostic fields for %s HTTP %d", tc.name, tc.code)
		}
	}
}

func TestLoadRigProbePostRequestError(t *testing.T) {
	// The URL error carries the input. It must not reach the diagnostic.
	d := &loadRigDriver{admin: &http.Client{}, bases: []string{"http://replica/%zz?private=secret"}}
	got, ok := probeProgressIssue.send(t.Context(), d, nil, nil)
	ms, found := strings.CutPrefix(got, "probe setup POST /api/issue-records returned HTTP 0 step=progress_issue status=0 stage=unknown cause=unknown elapsed_ms=")
	if _, err := strconv.ParseUint(ms, 10, 64); ok || !found || err != nil {
		t.Fatal("unexpected diagnostic for request creation error")
	}
}
