//go:build loadtest

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Four of the configured VUs do this work instead of drawing a random
// operation. Each VU owns its results, read only after the driver drains.
type loadRigProbes struct {
	metrics                           []string
	member                            loadRigIdentity
	memberClient                      *http.Client
	team, project                     string
	progressIssue, searchIssue        string
	privateIssue, privateTeam         string
	states                            [2]string
	progress, search                  []float64
	revocations, paired, torn, leaked int64
	incomplete                        [4]int64
}

const loadRigProbeVUs = 4

type loadRigProbeCounts struct {
	ProjectSamples int   `json:"projectSamples"`
	SearchSamples  int   `json:"searchSamples"`
	Revocations    int64 `json:"revocations"`
	PairedReads    int64 `json:"pairedReads"`
	Leaked         int64 `json:"leaked"`
	Torn           int64 `json:"torn"`
	Incomplete     int64 `json:"incomplete"`
}

func (p *loadRigProbes) counts() loadRigProbeCounts {
	return loadRigProbeCounts{len(p.progress), len(p.search), p.revocations, p.paired, p.leaked, p.torn,
		p.incomplete[0] + p.incomplete[1] + p.incomplete[2] + p.incomplete[3]}
}

func (p *loadRigProbes) measure(g *loadRigGateReport) {
	for i, group := range []struct {
		key    string
		values []float64
	}{{"projectProgress", p.progress}, {"search", p.search}} {
		if len(group.values) >= loadRigGateMinRequests && p.incomplete[i+1] == 0 {
			slices.Sort(group.values)
			value := loadRigPercentile(group.values, 99)
			g.DerivedStaleness[group.key] = &value
		}
	}
	bad := p.leaked + p.torn
	if bad > 0 || p.revocations >= loadRigGateMinRequests && p.paired >= loadRigGateMinRequests && p.incomplete[2]+p.incomplete[3] == 0 {
		g.UnauthorisedOrTornReads = &bad
	}
}

func loadRigProbeEndpoints(values []string) bool {
	if len(values) != 2 || values[0] == values[1] {
		return false
	}
	for _, raw := range values {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "http" || u.User != nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
	}
	return true
}

// Only accept the stage/cause pairs emitted by writeAdmissionWriter.
// A quoted comma may hide an apparent metric inside another description.
// Ambiguous evidence must stay unknown, even if one entry looks valid.
func loadRigProbeRefusal(header http.Header) (string, string) {
	var stage, cause string
	for _, line := range header.Values("Server-Timing") {
		if strings.ContainsAny(line, "\r\n\\") {
			return "unknown", "unknown"
		}
		for value := range strings.SplitSeq(line, ",") {
			metric := strings.Trim(value, " \t")
			if strings.Count(metric, `"`)%2 != 0 {
				return "unknown", "unknown"
			}
			if !strings.HasPrefix(metric, "write-refused") {
				continue
			}
			if stage != "" {
				return "unknown", "unknown"
			}
			switch metric {
			case `write-refused;desc="authorization projection_gate_busy"`:
				stage, cause = "authorization", "projection_gate_busy"
			case `write-refused;desc="metadata.work.admission work_budget"`:
				stage, cause = "metadata.work.admission", "work_budget"
			case `write-refused;desc="write.work_wait work_budget"`:
				stage, cause = "write.work_wait", "work_budget"
			case `write-refused;desc="write.lock_wait write_lock_busy"`:
				stage, cause = "write.lock_wait", "write_lock_busy"
			case `write-refused;desc="cold.slot_wait cold_slot_busy"`:
				stage, cause = "cold.slot_wait", "cold_slot_busy"
			case `write-refused;desc="mutation.lock_wait workspace_lock_busy"`:
				stage, cause = "mutation.lock_wait", "workspace_lock_busy"
			case `write-refused;desc="mutation.commit database_busy"`:
				stage, cause = "mutation.commit", "database_busy"
			case `write-refused;desc="mutation scratch_busy"`:
				stage, cause = "mutation", "scratch_busy"
			case `write-refused;desc="mutation deadline"`:
				stage, cause = "mutation", "deadline"
			case `write-refused;desc="mutation other"`:
				stage, cause = "mutation", "other"
			default:
				return "unknown", "unknown"
			}
		}
	}
	if stage == "" {
		return "unknown", "unknown"
	}
	return stage, cause
}

type loadRigProbePost uint8

const (
	probeProject loadRigProbePost = iota
	probePrivateTeam
	probeProgressIssue
	probeSearchIssue
	probePrivateIssue
)

// Paths and step labels are constants. The client error can contain a URL
// or a response body, so never include it in the failure text.
func (step loadRigProbePost) send(ctx context.Context, d *loadRigDriver, body, out any) (string, bool) {
	spec := [...]struct{ name, path string }{
		{"project", "/api/projects"},
		{"private_team", "/api/workspaces/" + loadRigWorkspace + "/teams"},
		{"progress_issue", "/api/issue-records"},
		{"search_issue", "/api/issue-records"},
		{"private_issue", "/api/issue-records"},
	}[step]
	stage, cause := "unknown", "unknown"
	start := time.Now()
	code, err := loadRigCallObserved(ctx, d.admin, http.MethodPost, d.bases[0]+spec.path, loadRigWorkspace, body, out, func(h http.Header) {
		stage, cause = loadRigProbeRefusal(h)
	})
	summary := fmt.Sprintf("step=%s status=%d stage=%s cause=%s elapsed_ms=%d", spec.name, code, stage, cause, time.Since(start).Milliseconds())
	if err != nil {
		return fmt.Sprintf("probe setup POST %s returned HTTP %d %s", spec.path, code, summary), false
	}
	return summary, true
}

// Create disposable resources before the measurement. None of their IDs is
// in the random workload. One ordinary member is reserved for revocation.
func loadRigPrepareProbes(t *testing.T, d *loadRigDriver, metrics []string, vus int) *loadRigProbes {
	t.Helper()
	if vus <= loadRigProbeVUs || d.rotateReads || !loadRigProbeEndpoints(d.bases) || !loadRigProbeEndpoints(metrics) ||
		d.fixture.Workspace != loadRigWorkspace || len(d.fixture.Teams) == 0 {
		t.Fatal("probes need two distinct local replicas, fixed routing and a test fixture")
	}
	p := &loadRigProbes{metrics: metrics, team: d.fixture.Teams[0].ID}
	for _, id := range d.fixture.Identities {
		if id.Role == "member" && id.ID != "" && id.ID != d.fixture.Admin.ID && id.Token != "" {
			p.member = id
			break
		}
	}
	if p.member.ID == "" {
		t.Fatal("need a non-admin member for access probes")
	}
	p.memberClient = loadRigClient(p.member, d.bases, d.admin.Transport, d.admin.Timeout)
	d.admin.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	p.memberClient.CheckRedirect = d.admin.CheckRedirect
	d.fixture.Identities = slices.DeleteFunc(slices.Clone(d.fixture.Identities), func(id loadRigIdentity) bool { return id.ID == p.member.ID || id.Token == p.member.Token })
	post := func(step loadRigProbePost, body, out any) string {
		summary, ok := step.send(t.Context(), d, body, out)
		if !ok {
			t.Fatal(summary)
		}
		return summary
	}
	var states connection[domain.WorkflowState]
	path := "/api/workflow-states?teamId=" + url.QueryEscape(p.team) + "&first=100"
	if code, err := loadRigCall(t.Context(), d.admin, http.MethodGet, d.bases[0]+path, loadRigWorkspace, nil, &states); err != nil {
		t.Fatalf("probe setup GET /api/workflow-states returned HTTP %d", code)
	}
	for _, state := range states.Nodes {
		switch state.Type {
		case "unstarted":
			p.states[0] = state.ID
		case "completed":
			p.states[1] = state.ID
		}
	}
	if p.states[0] == "" || p.states[1] == "" {
		t.Fatal("missing probe workflow states")
	}
	var project domain.Project
	projectSummary := post(probeProject, map[string]any{"name": "Probe progress", "teamIds": []string{p.team}}, &project)
	p.project = project.ID
	var team domain.Team
	teamSummary := post(probePrivateTeam, map[string]any{"name": "Probe private", "key": "PRVRIG", "private": true}, &team)
	if !team.Private || team.ID == "" || p.project == "" {
		if p.project == "" {
			t.Fatal("missing private team or project", projectSummary)
		}
		t.Fatal("missing private team or project", teamSummary)
	}
	p.privateTeam = team.ID
	issue := func(step loadRigProbePost, body map[string]any) string {
		var item domain.Issue
		summary := post(step, body, &item)
		if item.ID == "" {
			t.Fatal("probe issue missing", summary)
		}
		return item.ID
	}
	p.progressIssue = issue(probeProgressIssue, map[string]any{"title": "Project probe", "teamId": p.team, "stateId": p.states[0], "projectId": p.project})
	p.searchIssue = issue(probeSearchIssue, map[string]any{"title": "Search probe", "teamId": p.team})
	p.privateIssue = issue(probePrivateIssue, map[string]any{"title": "Private probe", "teamId": p.privateTeam})
	return p
}

func (p *loadRigProbes) run(ctx, window context.Context, d *loadRigDriver, vu *loadRigVU, think time.Duration) {
	lane := vu.index
	// Never let a warm-up write produce a measured sample.
	for !d.recording.Load() {
		if !scalePause(window, 10*time.Millisecond) {
			return
		}
	}
	for turn := 0; window.Err() == nil; turn++ {
		writer := turn % 2
		vu.base = d.bases[writer]
		peer := d.bases[1-writer]
		var ok bool
		switch lane {
		case 0:
			vu.base = p.metrics[writer]
			ok = d.request(ctx, vu, vu.client, "integration.status", http.MethodPost, loadRigDeliveryPath, nil, nil)
		case 1:
			ok = p.observeProgress(ctx, d, vu, peer, 1-turn%2)
		case 2:
			ok = p.observeSearch(ctx, d, vu, peer, turn)
		case 3:
			ok = p.revoke(ctx, d, vu)
		}
		if !ok {
			p.incomplete[lane]++
			// A failed write may have committed. Do not mistake a retry for
			// a new transition, or re-grant access after a failed denial.
			if lane != 0 {
				return
			}
		}
		if !scalePause(window, think) {
			return
		}
	}
}

// Start the clock at the successful write response and stop it at the
// first response from the other replica that contains the expected state.
func loadRigVisible(ctx context.Context, start time.Time, budget time.Duration, check func() (visible, ok bool)) (float64, bool) {
	for {
		visible, ok := check()
		elapsed := time.Since(start)
		if !ok {
			return 0, false
		}
		if visible {
			return float64(elapsed) / float64(time.Millisecond), true
		}
		if elapsed >= budget || !scalePause(ctx, 100*time.Millisecond) {
			return 0, false
		}
	}
}

func (p *loadRigProbes) observeProgress(ctx context.Context, d *loadRigDriver, vu *loadRigVU, peer string, completed int) bool {
	var issue domain.Issue
	if !d.request(ctx, vu, vu.client, "probe.state", http.MethodPatch, "/api/issue-records/"+p.progressIssue, map[string]string{"stateId": p.states[completed]}, &issue) ||
		issue.ID != p.progressIssue || issue.State.ID != p.states[completed] {
		return false
	}
	vu.base = peer
	elapsed, ok := loadRigVisible(ctx, time.Now(), 5*time.Second, func() (bool, bool) {
		var h domain.ProjectProgressHistory
		if !d.request(ctx, vu, vu.client, "probe.progress", http.MethodGet, "/api/projects/"+p.project+"/progress-history?limit=1", nil, &h) {
			return false, false
		}
		return len(h.ProgressHistory) == 1 && h.ProgressHistory[0].ScopeCount == 1 && h.ProgressHistory[0].CompletedIssueCount == completed, true
	})
	if ok {
		p.progress = append(p.progress, elapsed)
	}
	return ok
}

func (p *loadRigProbes) observeSearch(ctx context.Context, d *loadRigDriver, vu *loadRigVU, peer string, turn int) bool {
	marker := fmt.Sprintf("probe%x", vu.random.Uint64())
	priority := turn%4 + 1
	var item domain.Issue
	path := "/api/issue-records/" + p.searchIssue
	if !d.request(ctx, vu, vu.client, "probe.title", http.MethodPatch, path, map[string]any{"title": marker, "priority": priority}, &item) ||
		item.ID != p.searchIssue || item.Title != marker || item.Priority != priority {
		return false
	}
	vu.base = peer
	elapsed, ok := loadRigVisible(ctx, time.Now(), 2*time.Second, func() (bool, bool) {
		var results domain.SearchResponse
		if !d.request(ctx, vu, vu.client, "probe.search", http.MethodGet, "/api/search?types=issue&q="+marker, nil, &results) {
			return false, false
		}
		return slices.ContainsFunc(results.Results, func(v domain.SearchResult) bool {
			return v.Type == "issue" && v.ID == p.searchIssue && v.Title == marker
		}), true
	})
	if ok {
		p.search = append(p.search, elapsed)
	}
	var detail domain.Issue
	if !d.request(ctx, vu, vu.client, "probe.pair", http.MethodGet, path, nil, &detail) {
		return false
	}
	p.paired++
	if detail.ID != p.searchIssue || detail.Title != marker || detail.Priority != priority {
		p.torn++
	}
	return ok
}

func (p *loadRigProbes) revoke(ctx context.Context, d *loadRigDriver, vu *loadRigVU) bool {
	membership := "/api/workspaces/" + loadRigWorkspace + "/teams/" + p.privateTeam + "/members/" + p.member.ID
	path := "/api/issue-records/" + p.privateIssue
	writer := vu.base
	for _, grant := range []bool{true, false} {
		vu.base = writer
		if !d.request(ctx, vu, vu.client, "probe.membership", http.MethodPut, membership, map[string]bool{"member": grant}, nil) {
			return false
		}
		for _, base := range d.bases {
			vu.base = base
			if grant {
				var item domain.Issue
				if !d.request(ctx, vu, p.memberClient, "probe.granted", http.MethodGet, path, nil, &item) || item.ID != p.privateIssue || item.Team.ID != p.privateTeam {
					return false
				}
			} else if !p.denied(ctx, d, vu, path) {
				return false
			}
		}
	}
	p.revocations++
	return true
}

// A denied read is expected to return 404. Preserve the real status and
// never log the response body of a possible access violation.
func (p *loadRigProbes) denied(ctx context.Context, d *loadRigDriver, vu *loadRigVU, path string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, vu.base+path, nil)
	if err != nil {
		return false
	}
	request.Header.Set("X-Workspace-Key", loadRigWorkspace)
	start := time.Now()
	response, err := p.memberClient.Do(request)
	code := 0
	if err == nil {
		code = response.StatusCode
		if code >= 200 && code < 300 {
			p.leaked++
		}
		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}
	var timeout bool
	if e, ok := err.(net.Error); ok {
		timeout = e.Timeout()
	}
	cause := ""
	if code == http.StatusServiceUnavailable {
		cause = "other-503"
	}
	d.opStats("probe.revoked").add(code, time.Since(start), cause, err != nil, timeout, "", vu.random)
	return err == nil && code == http.StatusNotFound
}

func (c loadRigProbeCounts) complete() bool {
	return c.Incomplete == 0 && c.Torn == 0 && c.Leaked == 0 && c.ProjectSamples >= loadRigGateMinRequests && c.SearchSamples >= loadRigGateMinRequests && c.Revocations >= loadRigGateMinRequests && c.PairedReads >= loadRigGateMinRequests
}
