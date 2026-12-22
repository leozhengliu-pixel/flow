package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

// copyStampsProbe adds the two installed stamps by themselves when the store
// under test offers them.
var copyStampsProbe = func(*store.SQLiteStore, string) string { return "" }

// forceWait makes SQL reads wait for the copy again when the tree under test
// has that throwaway switch.
var forceWait = func(bool) bool { return false }

func (p *policyPeers) copyState(t *testing.T) string {
	t.Helper()
	state, err := p.peers.stores[1].WorkspacePeerState(t.Context(), p.workspace)
	text := fmt.Sprintf("%d/%d%s", state.InstalledRevision, state.MetadataRevision, copyStampsProbe(p.peers.stores[1], p.workspace))
	if err != nil {
		text += " " + err.Error()
	}
	if state.Current != (state.InstalledRevision == state.MetadataRevision) {
		text += fmt.Sprintf(" current=%v", state.Current)
	}
	return text
}

func copyProbeCases() []peerPolicyCase {
	cases := []peerPolicyCase{}
	for _, tc := range peerPolicyCases() {
		switch tc.name {
		case "directory read after provisioning is off", "file of an issue", "personal chat message about an issue", "project update in another team's group", "issue read by a run under way", "team list read by a run under way":
			cases = append(cases, tc)
		}
	}
	return cases
}

// newCopyProbe is the fixture with the second server's copy loaded.
func newCopyProbe(t *testing.T, tc peerPolicyCase) *policyPeers {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	p := newPolicyPeers(t)
	if tc.prepare != nil {
		tc.prepare(t, p)
	}
	time.Sleep(300 * time.Millisecond)
	if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	if served, answer := tc.use(t, p, 1); !served {
		t.Fatalf("not served before the change: %s", answer)
	}
	return p
}

// Which request on a server that missed the event ends the old answer of a
// reader outside the request gate.
func TestProbeRequestEndsOldPolicyAnswer(t *testing.T) {
	for _, tc := range copyProbeCases() {
		for _, path := range []string{"/api/projects", "/api/viewer", "", "/api/projects?wait"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				if path == "/api/projects?wait" {
					if !forceWait(false) {
						t.Skip("this tree has no switch")
					}
					defer forceWait(false)
				}
				p := newCopyProbe(t, tc)
				p.peers.stopListening(1)
				time.Sleep(300 * time.Millisecond)
				tc.change(p, t)
				if served, answer := tc.use(t, p, 1); !served {
					t.Fatalf("no old answer to end: %s", answer)
				}
				before, status := p.copyState(t), 0
				if path == "/api/projects?wait" {
					forceWait(true)
				}
				if path != "" {
					status, _ = p.get(t, p.admin, p.url(1)+strings.TrimSuffix(path, "?wait"), "", p.workspace)
				}
				after := p.copyState(t)
				at, _ := tc.use(t, p, 1)
				time.Sleep(2 * time.Second)
				later, _ := tc.use(t, p, 1)
				if withdrawn, _ := tc.use(t, p, 0); withdrawn {
					t.Fatal("the server that made the change still serves it")
				}
				// Always an error: a passing run prints nothing.
				t.Errorf("P1 %.24s | %s %d | old at once=%v after 2s=%v | copy %s -> %s, end %s", tc.name, path, status, at, later, before, after, p.copyState(t))
			})
		}
	}
}

// The copy's revision at every answer while the event about the change
// arrives. The second arm repeats the requests of the run in which an old
// answer came back.
func TestProbeCopyRevisionAtEachAnswer(t *testing.T) {
	for _, tc := range copyProbeCases() {
		if strings.HasPrefix(tc.name, "directory") || strings.HasPrefix(tc.name, "team list") {
			continue
		}
		for round := range 4 {
			requests := round%2 == 1
			t.Run(fmt.Sprintf("%s/%d", tc.name, round), func(t *testing.T) {
				p := newCopyProbe(t, tc)
				projects := func() {
					if status, _ := p.get(t, p.admin, p.url(1)+"/api/projects", "", p.workspace); status != http.StatusOK {
						t.Fatalf("projects: %d", status)
					}
				}
				if requests {
					projects()
					time.Sleep(300 * time.Millisecond)
					projects()
				}
				lines, last, repeats, uses := []string{"start " + p.copyState(t)}, "", 0, 0
				tc.change(p, t)
				answered := time.Now()
				use := func(mark string) bool {
					uses++
					at, before := time.Since(answered), p.copyState(t)
					served, answer := tc.use(t, p, 1)
					line := map[bool]string{true: "OLD", false: "new"}[served] + " " + before
					if after := p.copyState(t); after != before {
						line += "->" + after
					}
					if line == last && mark == "" {
						repeats++
						return served
					}
					if repeats > 0 {
						lines[len(lines)-1] += fmt.Sprintf(" x%d", repeats+1)
					}
					last, repeats = line, 0
					if !served {
						line += fmt.Sprintf(" (%.14s)", answer)
					}
					lines = append(lines, mark+at.Round(time.Millisecond).String()+" "+line)
					return served
				}
				for time.Since(answered) < 2*time.Second && use("") {
				}
				if requests {
					tc.use(t, p, 0)
					projects()
					use("after GET ")
				}
				for time.Since(answered) < 3*time.Second && uses < policyPosts-10 {
					use("")
				}
				projects()
				use("last GET ")
				t.Errorf("P3 %.14s requests=%v | %s", tc.name, requests, strings.Join(lines, "; "))
			})
		}
	}
}
