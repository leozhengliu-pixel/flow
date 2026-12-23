//go:build loadtest

package main

// TestLoadRigDrive drives a running Flow topology (one or two replicas) with
// a mixed workload and reports latency, throughput and errors per route
// class and per operation, plus per-replica resources and the bounded
// metadata counters from each replica's load-rig metrics listener
// (loadrig_metrics.go). scripts/loadrig/loadrig.sh runs it; see its help for
// the variables. Reports: FLOW_LOADRIG_OUT/<label>.json and <label>.md.
//
// TestLoadRigCompare puts two reports side by side (flag off vs on).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// loadRigOp is one kind of request of the mix. Composite operations (create
// then delete) record each request under its own name.
type loadRigOp struct {
	name   string
	weight float64
	admin  bool // runs as the workspace admin (settings, admin, deletes)
	write  bool // members only (guests read)
	run    func(ctx context.Context, d *loadRigDriver, vu *loadRigVU)
}

// The class and route pattern of every recorded request name; the pattern
// names the route in the server's HOT/COLD table (route_temperature.go).
var loadRigRequests = map[string][2]string{
	"integration.status":    {"hot-write", loadRigDeliveryRoute},
	"probe.title":           {"hot-write", "PATCH /api/issue-records/{id}"},
	"probe.state":           {"hot-write", "PATCH /api/issue-records/{id}"},
	"probe.search":          {"search", "GET /api/search"},
	"probe.progress":        {"hot-read", "GET /api/projects/{id}/progress-history"},
	"probe.membership":      {"cold-write", "PUT /api/workspaces/{workspaceKey}/teams/{teamId}/members/{userId}"},
	"probe.revoked":         {"hot-read", "GET /api/issue-records/{id}"},
	"probe.granted":         {"hot-read", "GET /api/issue-records/{id}"},
	"probe.pair":            {"hot-read", "GET /api/issue-records/{id}"},
	"issue.list":            {"hot-read", "GET /api/issue-records"},
	"issue.detail":          {"hot-read", "GET /api/issue-records/{id}"},
	"issue.history":         {"hot-read", "GET /api/issue-records/{id}/history"},
	"issue.groups":          {"hot-read", "GET /api/issue-records/groups"},
	"notifications":         {"hot-read", "GET /api/notifications"},
	"project.list":          {"hot-read", "GET /api/projects"},
	"project.list.page":     {"hot-read", "GET /api/projects"},
	"project.detail":        {"hot-read", "GET /api/projects/{id}"},
	"project.updates":       {"hot-read", "GET /api/projects/{id}/updates"},
	"project.history":       {"hot-read", "GET /api/projects/{id}/history"},
	"project.progress":      {"hot-read", "GET /api/projects/{id}/progress-history"},
	"document.list":         {"hot-read", "GET /api/documents"},
	"document.detail":       {"hot-read", "GET /api/documents/{id}"},
	"viewer":                {"hot-read", "GET /api/viewer"},
	"project.first":         {"hot-read", "GET /api/projects"},
	"document.first":        {"hot-read", "GET /api/documents"},
	"release.first":         {"hot-read", "GET /api/releases"},
	"team.list":             {"hot-read", "GET /api/teams"},
	"user.list":             {"hot-read", "GET /api/users"},
	"state.list":            {"hot-read", "GET /api/workflow-states"},
	"issue-label.list":      {"hot-read", "GET /api/issue-labels"},
	"label.list":            {"hot-read", "GET /api/labels"},
	"initiative.list":       {"hot-read", "GET /api/initiatives"},
	"review.list":           {"hot-read", "GET /api/reviews"},
	"account.bootstrap":     {"hot-read", "GET /api/account/bootstrap"},
	"account.settings":      {"hot-read", "GET /api/account/settings"},
	"issue.update":          {"hot-write", "PATCH /api/issue-records/{id}"},
	"issue.comment":         {"hot-write", "POST /api/issue-records/{id}/comments"},
	"issue.create":          {"hot-write", "POST /api/issue-records"},
	"document.update":       {"hot-write", "PATCH /api/documents/{id}"},
	"search":                {"search", "GET /api/search"},
	"sync.changes":          {"sync", "GET /api/sync/changes"},
	"page.bootstrap":        {"page-load", "GET /api/issue-records/bootstrap"},
	"apikey.issue.list":     {"api-key", "GET /api/issue-records"},
	"team.settings":         {"cold-read", "GET /api/teams/{id}/settings"},
	"admin.api-keys":        {"cold-read", "GET /api/api-keys"},
	"admin.webhooks":        {"cold-read", "GET /api/webhooks"},
	"admin.oauth-apps":      {"cold-read", "GET /api/oauth-applications"},
	"loop.settings":         {"cold-read", "GET /api/workspace/loop-settings"},
	"loop.list":             {"cold-read", "GET /api/loops"},
	"workflow.runs":         {"hot-read", "GET /api/workflow-runs"},
	"workflow.run":          {"workflow-run", "POST /api/workflows/{id}/run"},
	"project.update":        {"cold-write", "PATCH /api/projects/{id}"},
	"view.create":           {"cold-write", "POST /api/views"},
	"view.delete":           {"cold-write", "DELETE /api/views/{id}"},
	"label.create":          {"cold-write", "POST /api/labels"},
	"label.delete":          {"cold-write", "DELETE /api/labels/{id}"},
	"apikey.create":         {"cold-write", "POST /api/api-keys"},
	"apikey.revoke":         {"cold-write", "DELETE /api/api-keys/{id}"},
	"document.create":       {"cold-write", "POST /api/documents"},
	"document.delete":       {"cold-write", "DELETE /api/documents/{id}"},
	"issue.delete.create":   {"hot-write", "POST /api/issue-records"},
	"issue.delete":          {"cold-write", "DELETE /api/issue-records/{id}"},
	"loop.settings.update":  {"cold-write", "PATCH /api/workspace/loop-settings"},
	"agent.loop-run.start":  {"agent", "POST /api/loops/{id}/runs"},
	"agent.loop-run.poll":   {"agent", "GET /api/loops/{id}/runs/{runId}"},
	"agent.loop-run.finish": {"agent", "(run duration)"},
	"agent.chat":            {"agent", "POST /api/agent/chat"},
}

// Share exactly the same target selection and payloads with the replay planner.
func loadRigIssuePatch(vu *loadRigVU) (string, map[string]any) {
	id := vu.issues[vu.random.IntN(len(vu.issues))].ID
	return id, map[string]any{"priority": 1 + vu.random.IntN(4)}
}

func loadRigDocumentPatch(vu *loadRigVU) (string, map[string]any) {
	id := loadRigPickRef(vu, vu.documents)
	return id, map[string]any{"title": fmt.Sprintf("Load runbook (edit %d)", vu.random.IntN(1e6))}
}

func loadRigOps() []loadRigOp {
	issue := func(vu *loadRigVU) loadRigIssueRef { return vu.issues[vu.random.IntN(len(vu.issues))] }
	return []loadRigOp{
		{name: "issue.list", weight: 16, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			team := vu.identity.TeamIDs[vu.random.IntN(len(vu.identity.TeamIDs))]
			d.request(ctx, vu, vu.client, "issue.list", http.MethodGet, "/api/issue-records?projection=list&limit=50&teamId="+url.QueryEscape(team), nil, nil)
		}},
		{name: "issue.detail", weight: 16, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "issue.detail", http.MethodGet, "/api/issue-records/"+issue(vu).ID, nil, nil)
		}},
		{name: "issue.history", weight: 4, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "issue.history", http.MethodGet, "/api/issue-records/"+issue(vu).ID+"/history", nil, nil)
		}},
		{name: "issue.groups", weight: 2, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "issue.groups", http.MethodGet, "/api/issue-records/groups?groupBy=status", nil, nil)
		}},
		{name: "notifications", weight: 4, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "notifications", http.MethodGet, "/api/notifications", nil, nil)
		}},
		{name: "project.list", weight: 2, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.list", http.MethodGet, "/api/projects", nil, nil)
		}},
		{name: "project.list.page", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.list.page", http.MethodGet, "/api/projects?limit=1&includeTotal=true", nil, nil)
		}},
		{name: "project.detail", weight: 2, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.detail", http.MethodGet, "/api/projects/"+loadRigPickRef(vu, vu.projects), nil, nil)
		}},
		{name: "project.updates", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.updates", http.MethodGet, "/api/projects/"+loadRigPickRef(vu, vu.projects)+"/updates", nil, nil)
		}},
		{name: "project.history", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.history", http.MethodGet, "/api/projects/"+loadRigPickRef(vu, vu.projects)+"/history", nil, nil)
		}},
		{name: "project.progress", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.progress", http.MethodGet, "/api/projects/"+loadRigPickRef(vu, vu.projects)+"/progress-history?limit=1", nil, nil)
		}},
		{name: "document.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "document.list", http.MethodGet, "/api/documents", nil, nil)
		}},
		{name: "document.detail", weight: 2, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "document.detail", http.MethodGet, "/api/documents/"+loadRigPickRef(vu, vu.documents), nil, nil)
		}},
		{name: "viewer", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "viewer", http.MethodGet, "/api/viewer", nil, nil)
		}},
		// First pages of the paginated lists (weight 0 by default; MIX selects them).
		{name: "project.first", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.first", http.MethodGet, "/api/projects?first=5", nil, nil)
		}},
		{name: "document.first", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "document.first", http.MethodGet, "/api/documents?first=5", nil, nil)
		}},
		{name: "release.first", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "release.first", http.MethodGet, "/api/releases?first=5", nil, nil)
		}},
		{name: "team.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "team.list", http.MethodGet, "/api/teams?first=50", nil, nil)
		}},
		// Directory reads (weight 0 by default; the gate's directories mix selects them).
		{name: "user.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "user.list", http.MethodGet, "/api/users?first=50", nil, nil)
		}},
		{name: "state.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "state.list", http.MethodGet, "/api/workflow-states?first=50", nil, nil)
		}},
		{name: "issue-label.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "issue-label.list", http.MethodGet, "/api/issue-labels?first=50", nil, nil)
		}},
		{name: "label.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "label.list", http.MethodGet, "/api/labels", nil, nil)
		}},
		{name: "initiative.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "initiative.list", http.MethodGet, "/api/initiatives?first=50", nil, nil)
		}},
		{name: "review.list", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "review.list", http.MethodGet, "/api/reviews", nil, nil)
		}},
		{name: "account.bootstrap", run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "account.bootstrap", http.MethodGet, "/api/account/bootstrap", nil, nil)
		}},
		{name: "account.settings", weight: 1, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "account.settings", http.MethodGet, "/api/account/settings", nil, nil)
		}},
		{name: "issue.update", weight: 8, write: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			id, input := loadRigIssuePatch(vu)
			d.sent.Store(id, time.Now().UnixNano())
			d.request(ctx, vu, vu.client, "issue.update", http.MethodPatch, "/api/issue-records/"+id, input, nil)
		}},
		{name: "issue.comment", weight: 3, write: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "issue.comment", http.MethodPost, "/api/issue-records/"+issue(vu).ID+"/comments", map[string]any{"body": fmt.Sprintf("Load rig note %d", vu.random.IntN(1e6))}, nil)
		}},
		{name: "issue.create", weight: 1, write: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			team := vu.identity.TeamIDs[vu.random.IntN(len(vu.identity.TeamIDs))]
			d.request(ctx, vu, vu.client, "issue.create", http.MethodPost, "/api/issue-records", map[string]any{"title": fmt.Sprintf("Load rig issue %d", vu.random.IntN(1e6)), "teamId": team, "description": loadRigFiller("New", 800)}, nil)
		}},
		{name: "document.update", weight: 1, write: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			// Fixture documents carry their creator's owner grant, so other
			// team members are viewers (documentRole) and a member's edit is a
			// correct 403. Edit as a workspace admin, who owns every document.
			client := vu.client
			if !workspaceAdminRole(vu.identity.Role) {
				client = d.admin
			}
			id, input := loadRigDocumentPatch(vu)
			d.request(ctx, vu, client, "document.update", http.MethodPatch, "/api/documents/"+id, input, nil)
		}},
		{name: "search", weight: 4, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			query := os.Getenv("FLOW_LOADRIG_SEARCH_QUERY")
			if query == "" {
				query = "q=" + url.QueryEscape(d.pick(vu, d.fixture.Words))
				if types := os.Getenv("FLOW_LOADRIG_SEARCH_TYPES"); types != "" {
					query += "&types=" + url.QueryEscape(types)
				}
			}
			if vu.searchBearer != "" {
				d.requestWith(ctx, vu, d.keyClient, "search", http.MethodGet, "/api/search?"+query, nil, nil, vu.searchBearer)
				return
			}
			d.request(ctx, vu, vu.client, "search", http.MethodGet, "/api/search?"+query, nil, nil)
		}},
		{name: "sync.changes", weight: 5, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			if after := os.Getenv("FLOW_LOADRIG_SYNC_REPLAY_AFTER"); after != "" {
				d.request(ctx, vu, vu.client, "sync.changes", http.MethodGet, "/api/sync/changes?limit=1&after="+url.QueryEscape(after), nil, nil)
				return
			}
			// As the web sync client: it starts from the head of its snapshot,
			// never from the start of the log (the rig's replicas do not serve
			// the sync manifest, so the first read of an empty cursor only takes
			// the head), starts over from the head when the server asks for a
			// resync, and after a failed read catches up again only later
			// (Retry-After, then backing off).
			if time.Now().Before(vu.syncRetryAt) {
				return
			}
			failed := func() {
				vu.syncFailures++
				vu.syncRetryAt = time.Now().Add(min(loadRigSyncRetry<<min(vu.syncFailures-1, 4), 30*time.Second))
			}
			if vu.syncCursor == "" {
				var head struct {
					Head string `json:"head"`
				}
				if !d.request(ctx, vu, vu.client, "sync.changes", http.MethodGet, "/api/sync/changes?limit=1&maxBytes=262144&after=0", nil, &head) || head.Head == "" {
					failed()
					return
				}
				vu.syncFailures, vu.syncCursor = 0, head.Head
				return
			}
			var page struct {
				Next           string `json:"next"`
				HasMore        bool   `json:"hasMore"`
				ResyncRequired bool   `json:"resyncRequired"`
			}
			if !d.request(ctx, vu, vu.client, "sync.changes", http.MethodGet, "/api/sync/changes?limit=100&maxBytes=262144&after="+vu.syncCursor, nil, &page) {
				failed()
				return
			}
			vu.syncFailures = 0
			if page.ResyncRequired {
				vu.syncCursor = ""
			} else if page.Next != "" {
				vu.syncCursor = page.Next
			}
		}},
		{name: "page.bootstrap", weight: 0.5, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "page.bootstrap", http.MethodGet, "/api/issue-records/bootstrap", nil, nil)
		}},
		{name: "apikey.issue.list", weight: 3, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			if len(d.fixture.APIKeys) == 0 {
				return
			}
			key := d.fixture.APIKeys[vu.random.IntN(len(d.fixture.APIKeys))]
			d.requestWith(ctx, vu, d.keyClient, "apikey.issue.list", http.MethodGet, "/api/issue-records?projection=list&limit=50", nil, nil, key.Secret)
		}},
		{name: "team.settings", weight: 1, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			team := vu.identity.TeamIDs[vu.random.IntN(len(vu.identity.TeamIDs))]
			d.request(ctx, vu, vu.client, "team.settings", http.MethodGet, "/api/teams/"+team+"/settings", nil, nil)
		}},
		{name: "admin.api-keys", weight: 0.5, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, d.admin, "admin.api-keys", http.MethodGet, "/api/api-keys", nil, nil)
		}},
		{name: "admin.webhooks", weight: 0.5, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, d.admin, "admin.webhooks", http.MethodGet, "/api/webhooks", nil, nil)
		}},
		{name: "admin.oauth-apps", weight: 0.5, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, d.admin, "admin.oauth-apps", http.MethodGet, "/api/oauth-applications", nil, nil)
		}},
		{name: "loop.settings", weight: 0.5, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, d.admin, "loop.settings", http.MethodGet, "/api/workspace/loop-settings", nil, nil)
		}},
		{name: "loop.list", weight: 1, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "loop.list", http.MethodGet, "/api/loops", nil, nil)
		}},
		{name: "workflow.runs", weight: 0.5, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, d.admin, "workflow.runs", http.MethodGet, "/api/workflow-runs", nil, nil)
		}},
		{name: "workflow.run", weight: 0, write: true, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			if workflows := d.fixture.Extra["workflows"]; len(workflows) != 0 {
				d.request(ctx, vu, d.admin, "workflow.run", http.MethodPost, "/api/workflows/"+workflows[vu.random.IntN(len(workflows))]+"/run", map[string]any{}, nil)
			}
		}},
		{name: "project.update", weight: 1, write: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, vu.client, "project.update", http.MethodPatch, "/api/projects/"+loadRigPickRef(vu, vu.projects), map[string]any{"summary": fmt.Sprintf("Load rig summary %d", vu.random.IntN(1e6))}, nil)
		}},
		{name: "view.create", weight: 0.3, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			var view domain.SavedView
			if d.request(ctx, vu, d.admin, "view.create", http.MethodPost, "/api/views", map[string]any{"name": fmt.Sprintf("Load rig view %d", vu.random.IntN(1e6)), "resource": "issues", "scope": "workspace"}, &view) && view.ID != "" {
				d.request(ctx, vu, d.admin, "view.delete", http.MethodDelete, "/api/views/"+view.ID, nil, nil)
			}
		}},
		{name: "label.create", weight: 0.3, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			var label domain.IssueLabel
			if d.request(ctx, vu, d.admin, "label.create", http.MethodPost, "/api/labels", map[string]any{"name": fmt.Sprintf("Load rig label %d", vu.random.IntN(1e9)), "color": "#4cb782"}, &label) && label.ID != "" {
				d.request(ctx, vu, d.admin, "label.delete", http.MethodDelete, "/api/labels/"+label.ID, nil, nil)
			}
		}},
		{name: "apikey.create", weight: 0.2, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			var key struct {
				ID  string `json:"id"`
				Key struct {
					ID string `json:"id"`
				} `json:"key"`
			}
			if d.request(ctx, vu, d.admin, "apikey.create", http.MethodPost, "/api/api-keys", map[string]any{"name": fmt.Sprintf("Load rig key %d", vu.random.IntN(1e6)), "scopes": []string{"read"}}, &key) {
				if id := cmpOrString(key.Key.ID, key.ID); id != "" {
					d.request(ctx, vu, d.admin, "apikey.revoke", http.MethodDelete, "/api/api-keys/"+id, nil, nil)
				}
			}
		}},
		{name: "document.create", weight: 0.3, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			var document domain.Document
			team := d.fixture.Teams[vu.random.IntN(len(d.fixture.Teams))].ID
			if d.request(ctx, vu, d.admin, "document.create", http.MethodPost, "/api/documents", map[string]any{"title": "Load rig scratch", "content": loadRigFiller("Scratch", 16<<10), "teamIds": []string{team}}, &document) && document.ID != "" {
				d.request(ctx, vu, d.admin, "document.delete", http.MethodDelete, "/api/documents/"+document.ID, nil, nil)
			}
		}},
		{name: "issue.delete", weight: 0.3, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			var created domain.Issue
			team := d.fixture.Teams[vu.random.IntN(len(d.fixture.Teams))].ID
			if d.request(ctx, vu, d.admin, "issue.delete.create", http.MethodPost, "/api/issue-records", map[string]any{"title": "Load rig short-lived issue", "teamId": team}, &created) && created.ID != "" {
				d.request(ctx, vu, d.admin, "issue.delete", http.MethodDelete, "/api/issue-records/"+created.ID, nil, nil)
			}
		}},
		{name: "loop.settings.update", weight: 0.1, admin: true, run: func(ctx context.Context, d *loadRigDriver, vu *loadRigVU) {
			d.request(ctx, vu, d.admin, "loop.settings.update", http.MethodPatch, "/api/workspace/loop-settings", map[string]any{"maxConcurrentRuns": 4}, nil)
		}},
	}
}

func loadRigPickRef(vu *loadRigVU, refs []loadRigRef) string {
	if len(refs) == 0 {
		return "missing"
	}
	return refs[vu.random.IntN(len(refs))].ID
}

func loadRigVisibleRefs(identity loadRigIdentity, refs []loadRigRef) []loadRigRef {
	result := []loadRigRef{}
	for _, ref := range refs {
		if slices.Contains(identity.TeamIDs, ref.TeamID) {
			result = append(result, ref)
		}
	}
	if len(result) == 0 {
		return refs
	}
	return result
}

func cmpOrString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type loadRigVU struct {
	index      int
	identity   loadRigIdentity
	client     *http.Client
	base       string
	issues     []loadRigIssueRef
	projects   []loadRigRef
	documents  []loadRigRef
	random     *rand.Rand
	syncCursor string
	// syncRetryAt and syncFailures pace sync reads after a failed one.
	syncRetryAt  time.Time
	syncFailures int
	member       bool
	searchBearer string
	replaySlot   *loadRigR4Slot
}

// loadRigSyncRetry is the sync changes route's Retry-After.
const loadRigSyncRetry = 2 * time.Second

type loadRigOpStats struct {
	mu        sync.Mutex
	count     int64
	codes     map[int]int64
	busy      map[string]int64
	network   int64
	timeouts  int64
	samples   []float64
	outcomes  []int16 // Same reservoir slots as samples. HTTP status or a transport outcome.
	seen      int64
	examples  []string
	totalMs   float64
	maxMs     float64
	firstSeen time.Time
}

const (
	loadRigReservoir              = 100000
	loadRigTransportError   int16 = -1
	loadRigTransportTimeout int16 = -2
)

func (s *loadRigOpStats) add(code int, elapsed time.Duration, cause string, network, timeout bool, example string, random *rand.Rand) {
	ms := float64(elapsed) / float64(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count++
	if s.codes == nil {
		s.codes, s.busy = map[int]int64{}, map[string]int64{}
	}
	outcome := int16(code)
	switch {
	case timeout:
		outcome = loadRigTransportTimeout
		s.timeouts++
	case network:
		outcome = loadRigTransportError
		s.network++
	default:
		s.codes[code]++
	}
	if cause != "" {
		s.busy[cause]++
	}
	if example != "" && len(s.examples) < 3 && !slices.Contains(s.examples, example) {
		s.examples = append(s.examples, example)
	}
	s.totalMs += ms
	s.maxMs = max(s.maxMs, ms)
	s.seen++
	if len(s.samples) < loadRigReservoir {
		s.samples = append(s.samples, ms)
		s.outcomes = append(s.outcomes, outcome)
	} else if j := random.Int64N(s.seen); j < loadRigReservoir {
		s.samples[j] = ms
		s.outcomes[j] = outcome
	}
}

type loadRigDriver struct {
	warmupOverlap sync.Map // operation -> *loadRigOverlap
	fixture       loadRigFixture
	bases         []string
	rotateReads   bool
	planned       bool // -loadrig.planned: a user keeps its replica
	admin         *http.Client
	keyClient     *http.Client
	recording     atomic.Bool
	startAt       atomic.Int64 // UnixNano of the measured window's start and end
	endAt         atomic.Int64
	statsMu       sync.Mutex
	stats         map[string]*loadRigOpStats
	sent          sync.Map // issue id -> UnixNano of the last write sent
	projectLag    *loadRigProjectLag
	lagMu         sync.Mutex
	lags          []float64
	events        atomic.Int64
	eventTypes    sync.Map
	streams       loadRigStreamCoverage
	assignments   loadRigVUCounts
	answers       sync.Map // loadRigAnswer -> *atomic.Int64
	streamFail    atomic.Int64
	streamConn    atomic.Int64
	agentRuns     sync.Map // final status -> *atomic.Int64
	nextBase      atomic.Uint64
	errors500     atomic.Uint64
}

func (d *loadRigDriver) pick(vu *loadRigVU, values []string) string {
	if len(values) == 0 {
		return "missing"
	}
	return values[vu.random.IntN(len(values))]
}

func (d *loadRigDriver) opStats(name string) *loadRigOpStats {
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	stats, ok := d.stats[name]
	if !ok {
		stats = &loadRigOpStats{firstSeen: time.Now()}
		d.stats[name] = stats
	}
	return stats
}

func (d *loadRigDriver) request(ctx context.Context, vu *loadRigVU, client *http.Client, name, method, path string, input, out any) bool {
	return d.requestWith(ctx, vu, client, name, method, path, input, out, "")
}

// requestWith records one request. Admin requests and optional rotating reads
// exercise both replicas with the same credential. bearer is an API key secret.
func (d *loadRigDriver) requestWith(ctx context.Context, vu *loadRigVU, client *http.Client, name, method, path string, input, out any, bearer string) bool {
	var body io.Reader
	var payload []byte
	if input != nil {
		payload, _ = json.Marshal(input)
		body = bytes.NewReader(payload)
	}
	base := vu.base
	if vu.replaySlot == nil && !d.planned && (client == d.admin || d.rotateReads && method == http.MethodGet) {
		base = d.bases[d.nextBase.Add(1)%uint64(len(d.bases))]
	}
	request, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return false
	}
	request.Header.Set("X-Workspace-Key", d.fixture.Workspace)
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	var clientID string
	if d.projectLag != nil && name == "project.update" {
		clientID = d.projectLag.nextID()
		request.Header.Set("X-Client-ID", clientID)
	}
	began := time.Now()
	if end := d.endAt.Load(); vu.replaySlot == nil && end != 0 && began.UnixNano() >= end {
		return false
	}
	if vu.replaySlot != nil && !vu.replaySlot.start(began) {
		return false
	}
	if clientID != "" && d.inProjectWindow(began) {
		d.projectLag.begin(clientID, strings.TrimPrefix(path, "/api/projects/"), began)
	}
	response, err := client.Do(request)
	firstByte := time.Since(began)
	code, cause, example := 0, "", ""
	var raw []byte
	if err == nil {
		code = response.StatusCode
		if code >= 200 && code < 300 && out != nil {
			raw, err = io.ReadAll(io.LimitReader(response.Body, 256<<20))
		} else if code >= 300 {
			raw, err = io.ReadAll(io.LimitReader(response.Body, 4<<10))
			if err == nil {
				_, err = io.Copy(io.Discard, response.Body)
			}
		} else {
			_, err = io.Copy(io.Discard, response.Body)
		}
		response.Body.Close()
	}
	elapsed := time.Since(began)
	if slot := vu.replaySlot; slot != nil && slot.trace != nil {
		actor := vu.identity.ID
		if client == d.admin {
			actor = d.fixture.Admin.ID
		}
		slot.trace.record(slot.tick, slices.Index(d.bases, base), actor, method, path, payload)
	}
	var netErr net.Error
	timeout := err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout())
	if code >= 300 {
		message := strings.TrimSpace(string(raw))
		if len(message) > 160 {
			message = message[:160]
		}
		example = fmt.Sprintf("%d %s", code, message)
		if code == http.StatusServiceUnavailable {
			cause = loadRigRefusal(response.Header, message)
		}
	} else if err != nil && ctx.Err() == nil {
		example = "transport: " + strings.SplitN(err.Error(), ": ", 2)[0]
	}
	// Forced cancellation after the drain deadline also counts as a
	// failure for requests that started inside the measurement window.
	// A request counts when it started inside the measured window; one still
	// in flight at the end is waited for (up to its timeout) and counted.
	if start, end := d.startAt.Load(), d.endAt.Load(); start != 0 && began.UnixNano() < start {
		d.recordWarmupOverlap(name, start, began, elapsed, timeout, code)
	} else if start != 0 && (end == 0 || began.UnixNano() < end) {
		if clientID != "" {
			d.projectLag.finish(clientID, err == nil && code >= 200 && code < 300, elapsed, end)
		}
		d.opStats(name).add(code, elapsed, cause, err != nil, timeout, example, vu.random)
		d.countAnswer(slices.Index(d.bases, base), name, code, cause)
		if method == http.MethodGet && (name == "page.bootstrap" || os.Getenv("FLOW_LOADRIG_FIRST_BYTE") == "on") {
			// The response headers' arrival, reported as "<op>@ttfb".
			d.opStats(name+"@ttfb").add(code, firstByte, cause, err != nil, timeout, example, vu.random)
		}
		if code == http.StatusInternalServerError && os.Getenv("FLOW_LOADRIG_DIAGNOSE_500") == "1" && d.errors500.Add(1) <= 32 {
			// The rig sends no X-Request-ID, so this is server-generated.
			id := response.Header.Get("X-Request-ID")
			if len(id) == 32 && strings.Trim(id, "0123456789abcdef") == "" {
				fmt.Fprintf(os.Stderr, "loadrig HTTP 500: op=%s replica=%d request_id=%s\n", name, slices.Index(d.bases, base), id)
			}
		}
	}
	if err != nil || code < 200 || code > 299 {
		return false
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out) == nil
	}
	return true
}

func loadRigClient(identity loadRigIdentity, bases []string, transport http.RoundTripper, timeout time.Duration) *http.Client {
	jar, _ := cookiejar.New(nil)
	for _, base := range bases {
		u, _ := url.Parse(base)
		jar.SetCookies(u, []*http.Cookie{{Name: sessionCookieName, Value: identity.Token, Path: "/"}})
	}
	return &http.Client{Jar: jar, Transport: transport, Timeout: timeout}
}

// loadRigMix applies FLOW_LOADRIG_MIX. A mix lists the operations that run
// ("issue.update=1" runs only issue updates; every unlisted operation gets
// weight 0). A leading "default" entry keeps the default weights and only
// overrides the listed ones ("default,search=0").
func loadRigMix(t *testing.T, ops []loadRigOp) []loadRigOp {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("FLOW_LOADRIG_MIX"))
	if raw == "" {
		return ops
	}
	parts := strings.Split(raw, ",")
	if strings.TrimSpace(parts[0]) == "default" {
		parts = parts[1:]
	} else {
		for index := range ops {
			ops[index].weight = 0
		}
	}
	for _, part := range parts {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		weight, err := strconv.ParseFloat(value, 64)
		index := slices.IndexFunc(ops, func(op loadRigOp) bool { return op.name == name })
		if !ok || err != nil || weight < 0 || index < 0 {
			t.Fatalf("invalid FLOW_LOADRIG_MIX entry %q", part)
		}
		ops[index].weight = weight
	}
	return ops
}

type loadRigSample struct {
	At                time.Time `json:"at"`
	Replica           int       `json:"replica"`
	RSSBytes          int64     `json:"rssBytes"`
	CPUPercent        float64   `json:"cpuPercent"`
	HeapInuseBytes    uint64    `json:"heapInuseBytes"`
	Goroutines        int       `json:"goroutines"`
	ColdSlotWaiting   int64     `json:"coldSlotWaiting"`
	ColdSlotsHeld     int64     `json:"coldSlotsHeld"`
	CPUSecondsElapsed float64   `json:"cpuSeconds"`
}

func loadRigPS(pid string) (rss int64, cpu float64) {
	if pid == "" {
		return 0, 0
	}
	output, err := exec.Command("ps", "-o", "rss=,%cpu=", "-p", pid).Output()
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(string(output))
	if len(fields) >= 2 {
		kb, _ := strconv.ParseInt(fields[0], 10, 64)
		cpu, _ = strconv.ParseFloat(fields[1], 64)
		rss = kb * 1024
	}
	return rss, cpu
}

func loadRigMetrics(ctx context.Context, client *http.Client, endpoint string) (loadRigProcessMetrics, error) {
	var value loadRigProcessMetrics
	_, err := loadRigCall(ctx, client, http.MethodGet, endpoint+"/metrics", "", nil, &value)
	return value, err
}

// With no warm-up, even the first request must start after the initial
// counter sample. Otherwise SQL includes writes absent from the HTTP report.
func loadRigTrafficStart(ctx context.Context, warmup time.Duration) (wait func() bool, start func()) {
	if warmup > 0 {
		return func() bool { return ctx.Err() == nil }, func() {}
	}
	ready := make(chan struct{})
	return func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-ready:
			return ctx.Err() == nil
		}
	}, func() { close(ready) }
}

func TestLoadRigDrive(t *testing.T) {
	out := os.Getenv("FLOW_LOADRIG_OUT")
	if os.Getenv("FLOW_LOADRIG_DRIVE") != "1" || out == "" {
		t.Skip("set FLOW_LOADRIG_DRIVE=1, FLOW_LOADRIG_OUT, FLOW_LOADRIG_FIXTURE and FLOW_LOADRIG_BASES")
	}
	label := loadRigEnv("FLOW_LOADRIG_LABEL", "run")
	raw, err := os.ReadFile(os.Getenv("FLOW_LOADRIG_FIXTURE"))
	if err != nil {
		t.Fatal("FLOW_LOADRIG_FIXTURE unreadable")
	}
	var fixture loadRigFixture
	if json.Unmarshal(raw, &fixture) != nil || fixture.Workspace == "" || fixture.Admin.Token == "" || len(fixture.Issues) == 0 {
		t.Fatal("invalid load rig fixture (contents suppressed)")
	}
	bases := strings.Split(os.Getenv("FLOW_LOADRIG_BASES"), ",")
	metricURLs := strings.Split(loadRigEnv("FLOW_LOADRIG_METRICS", ""), ",")
	pids := strings.Split(loadRigEnv("FLOW_LOADRIG_PIDS", ""), ",")
	if len(bases) == 0 || bases[0] == "" {
		t.Fatal("FLOW_LOADRIG_BASES is required")
	}
	vus := loadRigEnvInt(t, "FLOW_LOADRIG_VUS", 10)
	duration := loadRigEnvDuration(t, "FLOW_LOADRIG_DURATION", time.Minute)
	warmup := loadRigEnvDuration(t, "FLOW_LOADRIG_WARMUP", 5*time.Second)
	think := loadRigEnvDuration(t, "FLOW_LOADRIG_THINK", 300*time.Millisecond)
	streams := loadRigEnvInt(t, "FLOW_LOADRIG_STREAMS", max(1, vus/2))
	agentEvery := loadRigEnvDuration(t, "FLOW_LOADRIG_AGENT_EVERY", 20*time.Second)
	agentMax := loadRigEnvInt(t, "FLOW_LOADRIG_AGENT_MAX", 0)
	agentChat := loadRigEnv("FLOW_LOADRIG_AGENT_CHAT", "on") == "on"
	sampleEvery := loadRigEnvDuration(t, "FLOW_LOADRIG_SAMPLE", 2*time.Second)
	timeout := loadRigEnvDuration(t, "FLOW_LOADRIG_REQUEST_TIMEOUT", 30*time.Second)
	if vus < 1 || duration <= 0 {
		t.Fatal("FLOW_LOADRIG_VUS and FLOW_LOADRIG_DURATION must be positive")
	}
	transport := &http.Transport{MaxIdleConnsPerHost: vus*2 + streams + 8, MaxConnsPerHost: 0, IdleConnTimeout: 30 * time.Second}
	defer transport.CloseIdleConnections()
	d := &loadRigDriver{fixture: fixture, bases: bases, rotateReads: os.Getenv("FLOW_LOADRIG_ROTATE_READS") == "on", stats: map[string]*loadRigOpStats{}}
	d.admin = loadRigClient(fixture.Admin, bases, transport, timeout)
	d.keyClient = &http.Client{Transport: transport, Timeout: timeout}
	ops := loadRigMix(t, loadRigOps())
	mixedReplay := *loadRigMixedInterval != 0
	replay := *loadRigR4Interval != 0 || mixedReplay
	if replay {
		if mixedReplay && *loadRigR4Interval != 0 {
			t.Fatal("select only one replay schedule")
		}
		if *loadRigEnableProbes || d.rotateReads || streams != 0 || agentEvery != 0 || os.Getenv("FLOW_LOADRIG_RATE") != "" ||
			os.Getenv("FLOW_LOADRIG_SEARCH_PRINCIPALS") == "mixed" || !mixedReplay && loadRigEnvInt(t, "FLOW_LOADRIG_SESSIONS", 0) != 0 {
			t.Fatal("replay requires fixed routing, no probes, rate override, mixed search, streams or agents. R4 also forbids session overrides")
		}
		think = 0 // Only the absolute slot schedule controls request starts.
	}
	totalWeight := 0.0
	for _, op := range ops {
		totalWeight += op.weight
	}
	if totalWeight <= 0 {
		t.Fatal("FLOW_LOADRIG_MIX leaves no operation with a positive weight")
	}
	var probes *loadRigProbes
	if *loadRigEnableProbes {
		probes = loadRigPrepareProbes(t, d, metricURLs, vus)
		fixture = d.fixture
	}
	members, readers, guests := []loadRigIdentity{}, []loadRigIdentity{}, []loadRigIdentity{}
	for _, identity := range fixture.Identities {
		if len(identity.TeamIDs) == 0 {
			continue
		}
		readers = append(readers, identity)
		if identity.Role != "guest" {
			members = append(members, identity)
		} else {
			guests = append(guests, identity)
		}
	}
	if len(readers) == 0 {
		readers = []loadRigIdentity{fixture.Admin}
		members = readers
	}
	// Check the restored fixture before measuring requests with its saved sessions.
	probeClient := loadRigClient(readers[0], bases, transport, timeout)
	for index, base := range bases {
		code, err := loadRigCall(t.Context(), probeClient, http.MethodGet, base+"/api/auth/session", "", nil, nil)
		if err != nil {
			t.Fatalf("fixture session probe on replica %d failed (HTTP status %d)", index, code)
		}
	}
	mixedSearch := os.Getenv("FLOW_LOADRIG_SEARCH_PRINCIPALS") == "mixed"
	var searchKeys []loadRigAPIKey
	if mixedSearch {
		for _, key := range fixture.APIKeys {
			if len(key.TeamIDs) > 0 {
				searchKeys = append(searchKeys, key)
			}
		}
		if len(guests) == 0 || len(members) == 0 || len(searchKeys) == 0 {
			t.Fatal("mixed-principal search requires members, guests and team-restricted API keys")
		}
	}
	visible := func(identity loadRigIdentity) []loadRigIssueRef {
		result := []loadRigIssueRef{}
		for _, ref := range fixture.Issues {
			if slices.Contains(identity.TeamIDs, ref.TeamID) {
				result = append(result, ref)
			}
		}
		if len(result) == 0 {
			result = fixture.Issues
		}
		return result
	}
	newVU := func(index int, identity loadRigIdentity, member bool) *loadRigVU {
		return &loadRigVU{index: index, identity: identity, client: loadRigClient(identity, bases, transport, timeout), base: bases[index%len(bases)],
			issues: visible(identity), projects: loadRigVisibleRefs(identity, fixture.Projects), documents: loadRigVisibleRefs(identity, fixture.Documents), random: rand.New(rand.NewPCG(uint64(index)+1, uint64(time.Now().UnixNano()))), member: member}
	}
	var backlog *loadRigBacklogDriver
	if *loadRigEnableBacklog {
		backlog = newLoadRigBacklog(fixture.Workspace, metricURLs)
		backlog.report.Before = backlog.checkpoint(t.Context())
	}
	epochs := newLoadRigEpochs(t, loadRigDatabaseConfig(t), fixture.WorkspaceID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	// FLOW_LOADRIG_RATE (operations per second, optional) paces the virtual
	// users to a fixed operation rate, for comparisons at equal throughput.
	var paced chan struct{}
	if raw := loadRigEnv("FLOW_LOADRIG_RATE", ""); raw != "" {
		rate, err := strconv.ParseFloat(raw, 64)
		if err != nil || rate <= 0 {
			t.Fatalf("FLOW_LOADRIG_RATE %q must be a positive number", raw)
		}
		paced = make(chan struct{})
		go func() {
			ticker := time.NewTicker(time.Duration(float64(time.Second) / rate))
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					select {
					case paced <- struct{}{}:
					default: // no user is ready: the slot passes
					}
				}
			}
		}()
	}

	metricsClient := &http.Client{Timeout: 5 * time.Second}
	samples := []loadRigSample{}
	first := make([]loadRigProcessMetrics, len(bases))
	last := make([]loadRigProcessMetrics, len(bases))
	var sampleMu sync.Mutex
	metricsOn := len(metricURLs) == len(bases) && metricURLs[0] != ""
	sample := func(record bool, boundary []loadRigProcessMetrics) {
		for index := range bases {
			entry := loadRigSample{At: time.Now().UTC(), Replica: index}
			if index < len(pids) {
				entry.RSSBytes, entry.CPUPercent = loadRigPS(pids[index])
			}
			if metricsOn {
				if value, err := loadRigMetrics(t.Context(), metricsClient, metricURLs[index]); err == nil {
					if boundary != nil {
						boundary[index] = value
					}
					entry.HeapInuseBytes, entry.Goroutines = value.HeapInuseBytes, value.Goroutines
					entry.ColdSlotWaiting, entry.ColdSlotsHeld = value.Counters["coldSlotWaiting"], value.Counters["coldSlotsHeld"]
					entry.CPUSecondsElapsed = value.CPUUserSeconds + value.CPUSystemSeconds
				}
			}
			if record {
				sampleMu.Lock()
				samples = append(samples, entry)
				sampleMu.Unlock()
			}
		}
	}

	var wait sync.WaitGroup
	// Realtime streams.
	if streams > 0 {
		d.projectLag = &loadRigProjectLag{prefix: strconv.FormatUint(rand.Uint64(), 36) + "-", limit: loadRigReservoir}
	}
	for index := range streams {
		identity := readers[index%len(readers)]
		client := loadRigClient(identity, bases, transport, 0)
		base := bases[index%len(bases)]
		wait.Add(1)
		go func() {
			defer wait.Done()
			d.stream(runCtx, client, base, index)
		}()
	}
	// Virtual users. FLOW_LOADRIG_SESSIONS (optional) shares that many member
	// sessions among all virtual users.
	sessions := loadRigEnvInt(t, "FLOW_LOADRIG_SESSIONS", 0)
	seenUsers := make(map[string]bool)
	newOrdinaryVU := func(index int, identity loadRigIdentity, member bool) *loadRigVU {
		d.assignments.ordinary(seenUsers, identity.ID, identity.Role)
		return newVU(index, identity, member)
	}
	randomVUs := vus
	var schedule *loadRigR4Replay
	if replay {
		randomVUs = 0
		if mixedReplay {
			schedule = newLoadRigMixedReplay(t, d, ops, members, newOrdinaryVU, vus, sessions, warmup, duration, *loadRigMixedInterval, *loadRigMixedSeed)
		} else {
			schedule = newLoadRigR4Replay(t, d, ops, members, newOrdinaryVU, vus, duration, *loadRigR4Interval, *loadRigR4Seed)
		}
	}
	awaitTraffic, startTraffic := loadRigTrafficStart(runCtx, warmup)
	var plan *loadRigPlan
	if *loadRigPlannedRate != "" {
		writers := make([]bool, vus)
		for i := range writers {
			writers[i] = i%4 != 3 || len(members) == len(readers)
		}
		if plan, err = newLoadRigPlan(*loadRigPlannedRate, ops, writers, warmup+duration+10*time.Second); err != nil {
			t.Fatal(err)
		}
		d.planned, plan.begin = true, time.Now()
	}
	for index := range randomVUs {
		if probes != nil && index < loadRigProbeVUs {
			d.assignments.ProbeVUs++
			vu := newVU(index, fixture.Admin, true)
			vu.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			wait.Add(1)
			go func() {
				defer wait.Done()
				if !awaitTraffic() {
					return
				}
				probes.run(ctx, runCtx, d, vu, think)
			}()
			continue
		}
		member := index%4 != 3 || len(members) == len(readers)
		identity := members[index%len(members)]
		if sessions > 0 {
			member, identity = true, members[index%min(sessions, len(members))]
		}
		if !member {
			identity = readers[index%len(readers)]
		}
		if mixedSearch {
			switch index % 4 {
			case 0, 3:
				identity, member = fixture.Admin, true
			case 1:
				identity, member = members[(index/4)%len(members)], true
			case 2:
				identity, member = guests[(index/4)%len(guests)], false
			}
		}
		vu := newOrdinaryVU(index, identity, member)
		if mixedSearch && index%4 == 3 {
			vu.searchBearer = searchKeys[(index/4)%len(searchKeys)].Secret
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			if !awaitTraffic() {
				return
			}
			if plan != nil {
				plan.run(ctx, runCtx, d, vu)
				return
			}
			// Spread the start over the first second.
			if !scalePause(runCtx, time.Duration(vu.random.IntN(1000))*time.Millisecond) {
				return
			}
			for runCtx.Err() == nil {
				pick := vu.random.Float64() * totalWeight
				var op loadRigOp
				for _, candidate := range ops {
					if pick < candidate.weight {
						op = candidate
						break
					}
					pick -= candidate.weight
				}
				if op.run == nil {
					continue
				}
				if op.write && !vu.member {
					op = ops[1] // guests read an issue instead
				}
				if paced != nil {
					// A fixed operation rate (FLOW_LOADRIG_RATE): wait for a slot.
					select {
					case <-paced:
					case <-runCtx.Done():
						return
					}
				}
				op.run(ctx, d, vu)
				if !scalePause(runCtx, time.Duration(float64(think)*(0.5+vu.random.Float64()))) {
					return
				}
			}
		}()
	}
	clear(seenUsers)
	// Agent traffic: loop runs and agent chat, behind the COLD per-replica limit.
	agentStarted := atomic.Int64{}
	if agentEvery > 0 && len(fixture.LoopIDs) > 0 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if !awaitTraffic() {
				return
			}
			var runs sync.WaitGroup
			defer runs.Wait()
			ticker := time.NewTicker(agentEvery)
			defer ticker.Stop()
			for turn := 0; ; turn++ {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
				}
				if agentMax > 0 && agentStarted.Load() >= int64(agentMax) {
					continue
				}
				agentStarted.Add(1)
				vu := newVU(100000+turn, fixture.Admin, true)
				vu.issues = fixture.Issues
				if agentChat && turn%2 == 1 {
					runs.Add(1)
					go func() {
						defer runs.Done()
						d.request(ctx, vu, d.admin, "agent.chat", http.MethodPost, "/api/agent/chat", map[string]any{"message": "Summarize this issue in one line.", "issueIds": []string{d.fixture.Issues[vu.random.IntN(len(d.fixture.Issues))].ID}}, nil)
					}()
					continue
				}
				runs.Add(1)
				go func() {
					defer runs.Done()
					d.loopRun(ctx, runCtx, vu)
				}()
			}
		}()
	}
	// Metrics sampling.
	wait.Add(1)
	go func() {
		defer wait.Done()
		ticker := time.NewTicker(sampleEvery)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				sample(d.recording.Load(), nil)
			}
		}
	}()
	if replay {
		// Drain the fixed warm-up before sampling counters. A busy user
		// must not suppress the first measured tick on only one side.
		var warming sync.WaitGroup
		schedule.start(ctx, runCtx, &warming, d, time.Now(), warmup, true)
		warming.Wait()
	} else if !scalePause(runCtx, warmup) {
		t.Fatal("run canceled during warmup")
	}
	sample(true, first)
	if epochs != nil {
		epochs.report.Start = epochs.epoch(t.Context())
	}
	streamsBefore := loadRigStreamCounts(t.Context(), metricsClient, metricURLs, metricsOn)
	// Taking the initial samples must not shorten the measured window.
	measuredStart := d.startMeasurement()
	timer := time.AfterFunc(duration, stopRun)
	startTraffic()
	defer timer.Stop()
	if backlog != nil {
		backlog.startMidpoint(runCtx, measuredStart, duration)
	}
	if replay {
		schedule.start(ctx, runCtx, &wait, d, measuredStart, duration, false)
	}
	<-runCtx.Done()
	measured := time.Since(measuredStart)
	streamsAfter := loadRigStreamCounts(t.Context(), metricsClient, metricURLs, metricsOn)
	d.endAt.Store(time.Now().UnixNano())
	d.recording.Store(false)
	if epochs != nil {
		epochs.report.End = epochs.epoch(t.Context())
	}
	// Requests in flight finish (or time out) and are counted.
	done := make(chan struct{})
	go func() { wait.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout + 10*time.Second):
		t.Log("in-flight requests did not finish within the request timeout")
	}
	cancel()
	<-done
	if backlog != nil {
		backlog.drained(t.Context())
	}
	// Include the work of requests that finished during drain. Missing
	// boundary samples must not be replaced by a stale periodic sample.
	sample(true, last)

	report := d.report(label, measured, vus, streams, bases, first, last, samples)
	loadRigStreamReport(report, streamsBefore, streamsAfter)
	if plan != nil {
		plan.report(report, time.Unix(0, d.startAt.Load()), time.Unix(0, d.endAt.Load()))
	}
	d.reportAnswers(report)
	if backlog != nil {
		backlog.finish(first[0].PID, last[0].PID)
		backlog.verifyReplicas(t.Context(), pids, metricURLs, first, last)
		report["postCommitBacklog"] = &backlog.report
	}
	if probes != nil {
		g := report["gate"].(loadRigGateReport)
		counts := probes.counts()
		g.Probes = &counts
		probes.measure(&g)
		report["gate"] = g
	}
	report["settings"] = map[string]any{"vus": vus, "rate": loadRigEnv("FLOW_LOADRIG_RATE", ""), "durationSeconds": duration.Seconds(), "warmupSeconds": warmup.Seconds(), "thinkMs": think.Milliseconds(),
		"streams": streams, "agentEverySeconds": agentEvery.Seconds(), "agentMax": agentMax, "agentStarted": agentStarted.Load(), "mix": os.Getenv("FLOW_LOADRIG_MIX"),
		"topology": os.Getenv("FLOW_LOADRIG_TOPOLOGY"), "flag": "on", "model": os.Getenv("FLOW_LOADRIG_MODEL"),
		"scale": fixture.Scale, "issues": fixture.IssueCount}
	if mixedReplay {
		report["mixedReplay"] = schedule
	} else if replay {
		report["r4Replay"] = schedule
	}
	// Read traces only after the final resource samples. A missing or
	// restarted replica must remain visible as incomplete evidence.
	var buildMarkdown string
	if metricsOn {
		traces := make([]store.LoadRigBuildTrace, len(metricURLs))
		for i, endpoint := range metricURLs {
			var snapshot store.LoadRigBuildTrace
			if _, err := loadRigCall(t.Context(), metricsClient, http.MethodGet, endpoint+"/build-slots", "", nil, &snapshot); err == nil {
				traces[i] = snapshot
			}
		}
		report["buildContention"], buildMarkdown = loadRigBuildReport(traces, first, last, d.startAt.Load(), d.endAt.Load())
	}
	if epochs != nil {
		epochs.finish(t.Context(), measuredStart)
		report["policyEpochs"] = &epochs.report
		buildMarkdown += epochs.report.markdown()
	}
	if err := loadRigWriteJSON(filepath.Join(out, label+".json"), report, 0o644); err != nil {
		t.Fatal(err)
	}
	markdown := loadRigMarkdown(report) + buildMarkdown
	if backlog != nil {
		markdown += backlog.report.markdown()
	}
	if replay {
		markdown += schedule.markdown()
	}
	if err := os.WriteFile(filepath.Join(out, label+".md"), []byte(markdown), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("load rig %s: %s", label, filepath.Join(out, label+".md"))
}

// stream holds one realtime connection and measures how long a write the
// driver sent takes to arrive as an event.
func (d *loadRigDriver) stream(ctx context.Context, client *http.Client, base string, stream int) {
	first := true
	for ctx.Err() == nil {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/realtime/events", nil)
		request.Header.Set("X-Workspace-Key", d.fixture.Workspace)
		d.streamConn.Add(1)
		response, err := client.Do(request)
		if err == nil && response.StatusCode == http.StatusOK {
			d.streamOpened(first)
			first = false
			scanner := bufio.NewScanner(response.Body)
			scanner.Buffer(make([]byte, 64<<10), 32<<20)
			for scanner.Scan() {
				line := scanner.Bytes()
				if !bytes.HasPrefix(line, []byte("data: ")) {
					continue
				}
				var event domain.RealtimeEvent
				if json.Unmarshal(line[6:], &event) != nil || event.Type == "" || event.Type == "connected" || event.Type == "presence.updated" {
					continue
				}
				if !d.recording.Load() {
					continue
				}
				if d.projectLag != nil && event.Type == "project.updated" {
					if at := time.Now(); d.inProjectWindow(at) {
						d.projectLag.observe(event, stream, at)
					}
				}
				d.events.Add(1)
				counter, _ := d.eventTypes.LoadOrStore(event.Type, &atomic.Int64{})
				counter.(*atomic.Int64).Add(1)
				if sent, ok := d.sent.Load(event.AggregateID); ok {
					lag := time.Since(time.Unix(0, sent.(int64)))
					if lag < 60*time.Second {
						d.lagMu.Lock()
						if len(d.lags) < loadRigReservoir {
							d.lags = append(d.lags, float64(lag)/float64(time.Millisecond))
						}
						d.lagMu.Unlock()
					}
				}
			}
			d.streamClosed(ctx, scanner.Err())
			response.Body.Close()
			if ctx.Err() == nil {
				d.streamFail.Add(1)
			}
		} else {
			d.streamHandshakeFailed(ctx, first)
			if err == nil {
				response.Body.Close()
			}
			if ctx.Err() == nil {
				d.streamFail.Add(1)
			}
		}
		if !scalePause(ctx, time.Second) {
			return
		}
	}
}

// loopRun starts one loop run on an issue and waits for it to finish.
// Requests use ctx; polling stops when the run window (window) ends.
func (d *loadRigDriver) loopRun(ctx, window context.Context, vu *loadRigVU) {
	loop := d.pick(vu, d.fixture.LoopIDs)
	ref := d.fixture.Issues[vu.random.IntN(len(d.fixture.Issues))]
	var run domain.LoopRun
	began := time.Now()
	if !d.request(ctx, vu, d.admin, "agent.loop-run.start", http.MethodPost, "/api/loops/"+loop+"/runs", map[string]any{"entityId": ref.Identifier}, &run) || run.ID == "" {
		d.countRun("start-failed")
		return
	}
	for window.Err() == nil {
		if !scalePause(window, time.Second) {
			break
		}
		var current domain.LoopRun
		if d.request(ctx, vu, d.admin, "agent.loop-run.poll", http.MethodGet, "/api/loops/"+loop+"/runs/"+run.ID, nil, &current) && current.Status != "" && current.Status != "running" && current.Status != "queued" {
			d.countRun(current.Status)
			if start := d.startAt.Load(); start != 0 && began.UnixNano() >= start {
				d.opStats("agent.loop-run.finish").add(http.StatusOK, time.Since(began), "", false, false, "", vu.random)
			}
			return
		}
	}
	d.countRun("unfinished-at-end")
}

func (d *loadRigDriver) countRun(status string) {
	counter, _ := d.agentRuns.LoadOrStore(status, &atomic.Int64{})
	counter.(*atomic.Int64).Add(1)
}

func loadRigPercentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	index := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	return sorted[max(0, min(len(sorted)-1, index))]
}

type loadRigOutcomeLatency struct {
	Count   int64    `json:"count"`
	Samples int      `json:"samples"`
	P95Ms   *float64 `json:"p95Ms"`
}

// Per-operation diagnostics use the original reservoir, including its
// replacements. A rare outcome can lose every sample and still have a count.
func (s *loadRigOpStats) latencyByOutcome() map[string]loadRigOutcomeLatency {
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := make(map[int16][]float64)
	for i, outcome := range s.outcomes {
		groups[outcome] = append(groups[outcome], s.samples[i])
	}
	result := make(map[string]loadRigOutcomeLatency)
	add := func(label string, outcome int16, count int64) {
		if count == 0 {
			return
		}
		values := groups[outcome]
		entry := loadRigOutcomeLatency{Count: count, Samples: len(values)}
		if len(values) > 0 {
			sort.Float64s(values)
			p95 := loadRigPercentile(values, 95)
			entry.P95Ms = &p95
		}
		result[label] = entry
	}
	for code, count := range s.codes {
		add(strconv.Itoa(code), int16(code), count)
	}
	add("transport", loadRigTransportError, s.network)
	add("timeout", loadRigTransportTimeout, s.timeouts)
	return result
}

type loadRigSummary struct {
	Count       int64            `json:"count"`
	RPS         float64          `json:"rps"`
	P50Ms       float64          `json:"p50Ms"`
	P95Ms       float64          `json:"p95Ms"`
	P99Ms       float64          `json:"p99Ms"`
	MaxMs       float64          `json:"maxMs"`
	MeanMs      float64          `json:"meanMs"`
	OK          int64            `json:"ok"`
	Status4xx   int64            `json:"status4xx"`
	Status5xx   int64            `json:"status5xx"`
	Busy503     map[string]int64 `json:"busy503,omitempty"`
	Network     int64            `json:"networkErrors"`
	Timeouts    int64            `json:"timeouts"`
	ErrorRate   float64          `json:"errorRate"`
	Class       string           `json:"class,omitempty"`
	Pattern     string           `json:"pattern,omitempty"`
	Temperature string           `json:"temperature,omitempty"`
	Codes       map[string]int64 `json:"codes,omitempty"`
	Examples    []string         `json:"examples,omitempty"`

	// Only populated for individual operations.
	LatencyByOutcome map[string]loadRigOutcomeLatency `json:"latencyByOutcome,omitempty"`
}

func loadRigSummarize(parts []*loadRigOpStats, seconds float64) loadRigSummary {
	summary := loadRigSummary{Busy503: map[string]int64{}, Codes: map[string]int64{}}
	all := []float64{}
	total := 0.0
	for _, part := range parts {
		part.mu.Lock()
		summary.Count += part.count
		summary.Network += part.network
		summary.Timeouts += part.timeouts
		for code, n := range part.codes {
			summary.Codes[strconv.Itoa(code)] += n
			switch {
			case code >= 200 && code < 300:
				summary.OK += n
			case code >= 400 && code < 500:
				summary.Status4xx += n
			case code >= 500:
				summary.Status5xx += n
			}
		}
		for cause, n := range part.busy {
			summary.Busy503[cause] += n
		}
		all = append(all, part.samples...)
		total += part.totalMs
		summary.MaxMs = max(summary.MaxMs, part.maxMs)
		for _, example := range part.examples {
			if len(summary.Examples) < 4 {
				summary.Examples = append(summary.Examples, example)
			}
		}
		part.mu.Unlock()
	}
	sort.Float64s(all)
	summary.P50Ms, summary.P95Ms, summary.P99Ms = loadRigPercentile(all, 50), loadRigPercentile(all, 95), loadRigPercentile(all, 99)
	if summary.Count > 0 {
		summary.MeanMs = total / float64(summary.Count)
		summary.ErrorRate = float64(summary.Status5xx+summary.Network+summary.Timeouts) / float64(summary.Count)
	}
	summary.RPS = float64(summary.Count) / max(seconds, 1e-9)
	if len(summary.Busy503) == 0 {
		summary.Busy503 = nil
	}
	return summary
}

func (d *loadRigDriver) report(label string, measured time.Duration, vus, streams int, bases []string, first, last []loadRigProcessMetrics, samples []loadRigSample) map[string]any {
	seconds := measured.Seconds()
	ops := map[string]loadRigSummary{}
	classes := map[string][]*loadRigOpStats{}
	all := []*loadRigOpStats{}
	d.statsMu.Lock()
	names := make([]string, 0, len(d.stats))
	for name := range d.stats {
		names = append(names, name)
	}
	d.statsMu.Unlock()
	sort.Strings(names)
	for _, name := range names {
		stats := d.opStats(name)
		meta := loadRigRequests[name]
		base, firstByte := strings.CutSuffix(name, "@ttfb")
		if firstByte {
			meta = [2]string{"first-byte", loadRigRequests[base][1]}
		}
		summary := loadRigSummarize([]*loadRigOpStats{stats}, seconds)
		summary.Class, summary.Pattern = meta[0], meta[1]
		summary.LatencyByOutcome = stats.latencyByOutcome()
		summary.Temperature = scaleRouteTemperature[meta[1]]
		if summary.Temperature == "" && strings.Contains(meta[1], " /") {
			summary.Temperature = "cold (not in the route table)"
		}
		ops[name] = summary
		classes[meta[0]] = append(classes[meta[0]], stats)
		if name != "agent.loop-run.finish" && !firstByte {
			all = append(all, stats)
		}
	}
	classSummaries := map[string]loadRigSummary{}
	for class, parts := range classes {
		summary := loadRigSummarize(parts, seconds)
		summary.Codes, summary.Examples = nil, nil
		classSummaries[class] = summary
	}
	overall := loadRigSummarize(all, seconds)
	overall.Codes, overall.Examples = nil, nil
	replicas := []map[string]any{}
	deltas := []map[string]int64{}
	for index := range bases {
		peakRSS, peakHeap, peakWaiting, peakHeld, peakGoroutines := int64(0), uint64(0), int64(0), int64(0), 0
		cpuSum, cpuSamples := 0.0, 0
		endRSS := int64(0)
		for _, entry := range samples {
			if entry.Replica != index {
				continue
			}
			peakRSS, peakHeap = max(peakRSS, entry.RSSBytes), max(peakHeap, entry.HeapInuseBytes)
			peakWaiting, peakHeld, peakGoroutines = max(peakWaiting, entry.ColdSlotWaiting), max(peakHeld, entry.ColdSlotsHeld), max(peakGoroutines, entry.Goroutines)
			cpuSum += entry.CPUPercent
			cpuSamples++
			endRSS = entry.RSSBytes
		}
		replica := map[string]any{"base": loadRigPathOnly(bases[index]), "peakRSSMiB": float64(peakRSS) / (1 << 20), "endRSSMiB": float64(endRSS) / (1 << 20),
			"peakHeapInuseMiB": float64(peakHeap) / (1 << 20), "peakGoroutines": peakGoroutines, "peakColdSlotWaiting": peakWaiting, "peakColdSlotsHeld": peakHeld}
		if cpuSamples > 0 {
			replica["psCPUPercentAvg"] = cpuSum / float64(cpuSamples)
		}
		if first[index].PID != 0 && first[index].PID == last[index].PID && last[index].At.After(first[index].At) {
			a, b := first[index], last[index]
			cpu := (b.CPUUserSeconds + b.CPUSystemSeconds) - (a.CPUUserSeconds + a.CPUSystemSeconds)
			replica["pid"] = b.PID
			replica["boundedMetadata"] = b.BoundedMetadata
			replica["cpuSeconds"] = cpu
			replica["cpuPercentOfOneCore"] = cpu / b.At.Sub(a.At).Seconds() * 100
			replica["maxRSSMiB"] = float64(b.MaxRSSBytes) / (1 << 20)
			replica["endHeapInuseMiB"] = float64(b.HeapInuseBytes) / (1 << 20)
			replica["gcRuns"] = b.NumGC - a.NumGC
			delta := map[string]int64{}
			for key, value := range b.Counters {
				if strings.HasSuffix(key, "Max") || strings.HasSuffix(key, "MaxNanos") || key == "dbPoolInUse" || key == "coldSlotWaiting" || key == "coldSlotsHeld" || key == "coldSlotQueues" {
					delta[key] = value // a gauge or a running maximum
					continue
				}
				delta[key] = value - a.Counters[key]
			}
			replica["counters"] = delta
			if loadRigGateCountersPresent(a.Counters) && loadRigGateCountersPresent(b.Counters) {
				deltas = append(deltas, delta)
			}
			replica["bounded"] = loadRigBoundedDerived(delta)
			replica["lockHolds"] = loadRigLockHolds(delta)
		}
		replicas = append(replicas, replica)
	}
	d.lagMu.Lock()
	lags := slices.Clone(d.lags)
	d.lagMu.Unlock()
	sort.Float64s(lags)
	eventTypes := map[string]int64{}
	d.eventTypes.Range(func(key, value any) bool {
		eventTypes[key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	agentRuns := map[string]int64{}
	d.agentRuns.Range(func(key, value any) bool {
		agentRuns[key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	gate := loadRigGate(ops, deltas)
	gate.RunCost = loadRigCost(first, last, overall.OK)
	d.warmupOverlap.Range(func(key, value any) bool {
		if gate.WarmupOverlap == nil {
			gate.WarmupOverlap = map[string]loadRigWarmupStats{}
		}
		entry := value.(*loadRigOverlap)
		entry.mu.Lock()
		gate.WarmupOverlap[key.(string)] = entry.stats
		entry.mu.Unlock()
		return true
	})
	return map[string]any{
		"label": label, "measuredSeconds": seconds, "vus": vus, "replicas": replicas, "overall": overall, "classes": classSummaries, "ops": ops,
		// Use the request boundaries, excluding setup and in-flight drain.
		"measurementStartUnixNano": d.startAt.Load(),
		"measurementEndUnixNano":   d.endAt.Load(),
		"vuAssignments":            d.assignments,
		"realtime": map[string]any{"streams": streams, "connects": d.streamConn.Load(), "dropsOrFailures": d.streamFail.Load(), "events": d.events.Load(),
			"everOnlineAtStart": d.streams.openedAtStart, "firstHandshakeFailures": d.streams.firstFailures, "reconnectFailures": d.streams.retryFailures,
			"measurementEOF": d.streams.endedEOF, "measurementScanErrors": d.streams.endedError,
			"onlineAtStart": d.streams.atStart, "disconnectsDuringMeasurement": d.streams.disconnects,
			"eventsPerSecond": float64(d.events.Load()) / max(seconds, 1e-9), "lagSamples": len(lags), "lagP50Ms": loadRigPercentile(lags, 50),
			"lagP95Ms": loadRigPercentile(lags, 95), "lagP99Ms": loadRigPercentile(lags, 99), "eventTypes": eventTypes,
			"projectUpdate": d.projectLag.report()},
		"agentRuns": agentRuns, "samples": samples, "gate": gate,
	}
}

func loadRigBoundedDerived(c map[string]int64) map[string]float64 {
	ms := func(nanos int64) float64 { return float64(nanos) / 1e6 }
	avg := func(nanos, count int64) float64 {
		if count == 0 {
			return 0
		}
		return ms(nanos) / float64(count)
	}
	hotWaits := c["writerLockWaits"] - c["coldWriterLockWaits"]
	hotNanos := c["writerLockWaitNanos"] - c["coldWriterWaitNanos"]
	derived := map[string]float64{}
	for key, value := range c {
		if strings.HasPrefix(key, "coldPublishFallback ") && value != 0 {
			derived[key] = float64(value)
		}
	}
	for key, value := range map[string]float64{
		"coldSlotAcquisitions": float64(c["coldSlotAcquisitions"]), "coldSlotRefusals": float64(c["coldSlotRefusals"]),
		"coldSlotWaits": float64(c["coldSlotWaits"]), "coldSlotWaitAvgMs": avg(c["coldSlotWaitNanos"], c["coldSlotWaits"]), "coldSlotWaitMaxMs": ms(c["coldSlotWaitMaxNanos"]),
		"coldFacadeDecodes": float64(c["coldFacadeDecodes"]), "coldFacadeDecodeAvgMs": avg(c["coldFacadeDecodeNanos"], c["coldFacadeDecodes"]),
		"coldViewDecodes": float64(c["coldViewReads"]), "coldViewDecodeAvgMs": avg(c["coldViewDecodeNanos"], c["coldViewReads"]), "coldViewFailures": float64(c["coldViewFailures"]),
		"coldWriteLockHolds": float64(c["coldWriteLockHolds"]), "coldWriteLockAvgMs": avg(c["coldWriteLockNanos"], c["coldWriteLockHolds"]), "coldWriteLockMaxMs": ms(c["coldWriteLockMaxNanos"]),
		"writerLockWaits": float64(c["writerLockWaits"]), "writerLockWaitAvgMs": avg(c["writerLockWaitNanos"], c["writerLockWaits"]), "writerLockWaitMaxMs": ms(c["writerLockWaitMax"]),
		"hotWriterLockWaits": float64(hotWaits), "hotWriterLockWaitAvgMs": avg(hotNanos, hotWaits),
		"coldWriterLockWaits": float64(c["coldWriterLockWaits"]), "coldWriterLockWaitAvgMs": avg(c["coldWriterWaitNanos"], c["coldWriterLockWaits"]),
		"coldWriteSyncAvgMs": avg(c["coldWriteSyncNanos"], c["coldWriteLockHolds"]), "coldWritePublishAvgMs": avg(c["coldWritePublishNanos"], c["coldWriteLockHolds"]),
		"coldWriteRefreshes": float64(c["coldWriteRefreshes"]), "coldWriteRefreshAvgMs": avg(c["coldWriteRefreshNanos"], c["coldWriteRefreshes"]),
		"coldPublishBaseAvgMs":    avg(c["coldPublishBaseNanos"], c["coldWriteLockHolds"]),
		"coldPublishIncrementals": float64(c["coldPublishIncrementals"]), "coldPublishIncrementalAvgMs": avg(c["coldPublishIncrementalNanos"], c["coldPublishIncrementals"]),
		"coldPublishFulls": float64(c["coldPublishFulls"]), "coldPublishFullAvgMs": avg(c["coldPublishFullNanos"], c["coldPublishFulls"]),
		"coldPublishUnchanged": float64(c["coldPublishUnchanged"]), "coldPublishFallbacks": float64(c["coldPublishFallbacks"]),
		"coldDecodeImageHits": float64(c["coldDecodeImageHits"]), "coldDecodeImageBuilds": float64(c["coldDecodeImageBuilds"]),
		"coldDecodeRecordsReused": float64(c["coldDecodeElementReuses"]), "coldDecodeRecordsDecoded": float64(c["coldDecodeElementDecodes"]),
		"coldDecodeCopyAvgMs": avg(c["coldDecodeCopyNanos"], c["coldDecodeImageHits"]+c["coldDecodeImageBuilds"]), "coldDecodeCachedMiB": float64(c["coldDecodeCachedBytes"]) / (1 << 20),
		"reloadIncrementals": float64(c["reloadIncrementals"]), "reloadIncrementalAvgMs": avg(c["reloadIncrementalNanos"], c["reloadIncrementals"]),
		"reloadFulls": float64(c["reloadFulls"]), "reloadFullAvgMs": avg(c["reloadFullNanos"], c["reloadFulls"]),
		"coldFullWriteDecodes": float64(c["coldFullWriteDecodes"]), "coldFullWriteDecodeSkips": float64(c["coldFullWriteDecodeSkips"]),
	} {
		derived[key] = value
	}
	return derived
}

// loadRigLockHolds lists the writers by their total write-lock hold in the
// run, longest first: holds, total, average and longest hold in ms.
func loadRigLockHolds(c map[string]int64) []map[string]any {
	holds := []map[string]any{}
	for key, nanos := range c {
		name, ok := strings.CutPrefix(key, "writeLockHold ")
		if !ok {
			continue
		}
		if name, ok = strings.CutSuffix(name, " nanos"); !ok || nanos == 0 {
			continue
		}
		count := c["writeLockHold "+name+" holds"]
		holds = append(holds, map[string]any{"writer": name, "holds": count, "totalMs": float64(nanos) / 1e6,
			"avgMs": float64(nanos) / 1e6 / float64(max(count, 1)), "maxMs": float64(c["writeLockHold "+name+" Max"]) / 1e6})
	}
	sort.Slice(holds, func(i, j int) bool { return holds[i]["totalMs"].(float64) > holds[j]["totalMs"].(float64) })
	return holds
}

var loadRigClassOrder = []string{"hot-read", "hot-write", "search", "sync", "page-load", "api-key", "cold-read", "cold-write", "workflow-run", "agent"}

func loadRigMarkdown(report map[string]any) string {
	var b strings.Builder
	raw, _ := json.Marshal(report)
	var r struct {
		Label    string                    `json:"label"`
		Seconds  float64                   `json:"measuredSeconds"`
		Settings map[string]any            `json:"settings"`
		Assigned loadRigVUCounts           `json:"vuAssignments"`
		Overall  loadRigSummary            `json:"overall"`
		Classes  map[string]loadRigSummary `json:"classes"`
		Ops      map[string]loadRigSummary `json:"ops"`
		Replicas []map[string]any          `json:"replicas"`
		Realtime map[string]any            `json:"realtime"`
		Agent    map[string]int64          `json:"agentRuns"`
		Gate     loadRigGateReport         `json:"gate"`
	}
	_ = json.Unmarshal(raw, &r)
	fmt.Fprintf(&b, "# Load rig run %s\n\n", r.Label)
	settings, _ := json.Marshal(r.Settings)
	fmt.Fprintf(&b, "Measured %.0fs. Settings: `%s`\n\n", r.Seconds, settings)
	fmt.Fprintf(&b, "Assigned %d ordinary VUs to %d distinct users, including %d guest VUs with %d distinct guests. Probe VUs %d.\n\n",
		r.Assigned.OrdinaryVUs, r.Assigned.OrdinaryIdentities, r.Assigned.GuestVUs, r.Assigned.GuestIdentities, r.Assigned.ProbeVUs)
	fmt.Fprintf(&b, "Overall: %d requests, %.1f req/s, p50 %.0f ms, p95 %.0f ms, p99 %.0f ms, error rate %.2f%% (5xx/transport), 4xx %d.\n\n",
		r.Overall.Count, r.Overall.RPS, r.Overall.P50Ms, r.Overall.P95Ms, r.Overall.P99Ms, r.Overall.ErrorRate*100, r.Overall.Status4xx)
	b.WriteString("## Route classes\n\n| class | requests | req/s | p50 ms | p95 ms | p99 ms | max ms | 4xx | 5xx | 503 causes | transport |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|\n")
	for _, class := range loadRigClassOrder {
		s, ok := r.Classes[class]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "| %s | %d | %.2f | %.0f | %.0f | %.0f | %.0f | %d | %d | %s | %d |\n", class, s.Count, s.RPS, s.P50Ms, s.P95Ms, s.P99Ms, s.MaxMs, s.Status4xx, s.Status5xx, loadRigCauses(s.Busy503), s.Network+s.Timeouts)
	}
	b.WriteString("\n## Operations\n\n| op | route | temperature | n | p50 | p95 | p99 | codes | sample errors |\n|---|---|---|---:|---:|---:|---:|---|---|\n")
	names := make([]string, 0, len(r.Ops))
	for name := range r.Ops {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := r.Ops[name]
		codes, _ := json.Marshal(s.Codes)
		examples := strings.ReplaceAll(strings.Join(s.Examples, " / "), "|", "\\|")
		examples = strings.ReplaceAll(examples, "\n", " ")
		fmt.Fprintf(&b, "| %s | `%s` | %s | %d | %.0f | %.0f | %.0f | `%s` | %s |\n", name, s.Pattern, s.Temperature, s.Count, s.P50Ms, s.P95Ms, s.P99Ms, codes, examples)
	}
	b.WriteString("\n## Replicas\n\n")
	for index, replica := range r.Replicas {
		bounded, _ := json.Marshal(replica["bounded"])
		fmt.Fprintf(&b, "- replica %d (flag on: %v): peak RSS %.0f MiB (ps), end RSS %.0f MiB, max RSS %.0f MiB (getrusage), peak heap in use %.0f MiB, CPU %.1fs (%.0f%% of one core; ps avg %.0f%%), GC runs %v, peak goroutines %v, peak COLD queue %v, peak COLD held %v\n  - bounded: `%s`\n",
			index, replica["boundedMetadata"], loadRigNumber(replica["peakRSSMiB"]), loadRigNumber(replica["endRSSMiB"]), loadRigNumber(replica["maxRSSMiB"]), loadRigNumber(replica["peakHeapInuseMiB"]),
			loadRigNumber(replica["cpuSeconds"]), loadRigNumber(replica["cpuPercentOfOneCore"]), loadRigNumber(replica["psCPUPercentAvg"]), replica["gcRuns"], replica["peakGoroutines"], replica["peakColdSlotWaiting"], replica["peakColdSlotsHeld"], bounded)
		if holds, _ := replica["lockHolds"].([]any); len(holds) > 0 {
			b.WriteString("\n  | write-lock holder (replica " + strconv.Itoa(index) + ") | holds | total ms | avg ms | max ms |\n  |---|---:|---:|---:|---:|\n")
			for _, entry := range holds[:min(15, len(holds))] {
				hold, _ := entry.(map[string]any)
				fmt.Fprintf(&b, "  | %v | %.0f | %.0f | %.1f | %.0f |\n", hold["writer"], loadRigNumber(hold["holds"]), loadRigNumber(hold["totalMs"]), loadRigNumber(hold["avgMs"]), loadRigNumber(hold["maxMs"]))
			}
			b.WriteString("\n")
		}
	}
	realtime, _ := json.Marshal(r.Realtime)
	agent, _ := json.Marshal(r.Agent)
	fmt.Fprintf(&b, "\n## Realtime\n\n`%s`\n\n## Agent runs (final status)\n\n`%s`\n", realtime, agent)
	b.WriteString(loadRigGateMarkdown(r.Gate))
	return b.String()
}

func loadRigNumber(value any) float64 {
	number, _ := value.(float64)
	return number
}

func loadRigCauses(causes map[string]int64) string {
	if len(causes) == 0 {
		return ""
	}
	parts := []string{}
	for cause, n := range causes {
		parts = append(parts, fmt.Sprintf("%s %d", cause, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// TestLoadRigCompare writes FLOW_LOADRIG_COMPARE_OUT (markdown) comparing
// the reports FLOW_LOADRIG_COMPARE_A (baseline, flag off) and _B (flag on).
func TestLoadRigCompare(t *testing.T) {
	a, b, outPath := os.Getenv("FLOW_LOADRIG_COMPARE_A"), os.Getenv("FLOW_LOADRIG_COMPARE_B"), os.Getenv("FLOW_LOADRIG_COMPARE_OUT")
	if a == "" || b == "" || outPath == "" {
		t.Skip("set FLOW_LOADRIG_COMPARE_A, _B and _OUT")
	}
	type report struct {
		Label    string                    `json:"label"`
		Overall  loadRigSummary            `json:"overall"`
		Classes  map[string]loadRigSummary `json:"classes"`
		Ops      map[string]loadRigSummary `json:"ops"`
		Replicas []map[string]any          `json:"replicas"`
		Realtime map[string]any            `json:"realtime"`
	}
	read := func(path string) report {
		raw, err := os.ReadFile(path)
		var value report
		if err != nil || json.Unmarshal(raw, &value) != nil {
			t.Fatalf("unreadable report %s", path)
		}
		return value
	}
	left, right := read(a), read(b)
	var md strings.Builder
	fmt.Fprintf(&md, "# %s vs %s\n\n| class | req/s | p50 ms | p95 ms | p99 ms | 5xx+transport | 503 causes |\n|---|---|---|---|---|---|---|\n", left.Label, right.Label)
	pair := func(x, y float64, format string) string {
		return fmt.Sprintf(format+" → "+format, x, y)
	}
	row := func(name string, x, y loadRigSummary) {
		fmt.Fprintf(&md, "| %s | %s | %s | %s | %s | %d → %d | %s → %s |\n", name, pair(x.RPS, y.RPS, "%.2f"), pair(x.P50Ms, y.P50Ms, "%.0f"), pair(x.P95Ms, y.P95Ms, "%.0f"), pair(x.P99Ms, y.P99Ms, "%.0f"),
			x.Status5xx+x.Network+x.Timeouts, y.Status5xx+y.Network+y.Timeouts, cmpOrString(loadRigCauses(x.Busy503), "-"), cmpOrString(loadRigCauses(y.Busy503), "-"))
	}
	row("overall", left.Overall, right.Overall)
	for _, class := range loadRigClassOrder {
		x, okX := left.Classes[class]
		y, okY := right.Classes[class]
		if okX || okY {
			row(class, x, y)
		}
	}
	md.WriteString("\n| op | p95 ms | 5xx |\n|---|---|---|\n")
	names := []string{}
	for name := range right.Ops {
		names = append(names, name)
	}
	for name := range left.Ops {
		if _, ok := right.Ops[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		x, y := left.Ops[name], right.Ops[name]
		fmt.Fprintf(&md, "| %s | %s | %d → %d |\n", name, pair(x.P95Ms, y.P95Ms, "%.0f"), x.Status5xx, y.Status5xx)
	}
	md.WriteString("\n| replica | peak RSS MiB | peak heap MiB | CPU s |\n|---|---|---|---|\n")
	for index := range max(len(left.Replicas), len(right.Replicas)) {
		get := func(r report, key string) float64 {
			if index < len(r.Replicas) {
				return loadRigNumber(r.Replicas[index][key])
			}
			return 0
		}
		fmt.Fprintf(&md, "| %d | %s | %s | %s |\n", index, pair(get(left, "peakRSSMiB"), get(right, "peakRSSMiB"), "%.0f"), pair(get(left, "peakHeapInuseMiB"), get(right, "peakHeapInuseMiB"), "%.0f"), pair(get(left, "cpuSeconds"), get(right, "cpuSeconds"), "%.1f"))
	}
	fmt.Fprintf(&md, "\nRealtime lag p95: %.0f → %.0f ms; events/s %.1f → %.1f\n", loadRigNumber(left.Realtime["lagP95Ms"]), loadRigNumber(right.Realtime["lagP95Ms"]), loadRigNumber(left.Realtime["eventsPerSecond"]), loadRigNumber(right.Realtime["eventsPerSecond"]))
	if err := os.WriteFile(outPath, []byte(md.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
