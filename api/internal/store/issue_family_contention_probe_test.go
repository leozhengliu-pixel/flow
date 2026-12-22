package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"flow/api/internal/domain"
)

// TEMPORARY measurement, never committed. The same file runs on main and on
// the branch; the row writer's hooks exist only where that writer does.
var (
	familyMember    func(*testing.T, scaleFixture) (domain.User, string)
	familyAuthority func(*testing.T, *SQLiteStore, string, domain.User, string) context.Context
)

func familyPolicy(t *testing.T, s *SQLiteStore, workspace string, actor domain.User) context.Context {
	stamp, epoch, err := s.accessStampAndEpoch(t.Context(), workspace)
	if err != nil || epoch == "" {
		t.Fatalf("policy: %q %v", epoch, err)
	}
	read := &IssueWriteAuthorizationRead{pointPolicy: true, pointStamp: stamp, pointEpoch: epoch, owner: &ResourceRead{store: s}, query: IssueRecordQuery{Workspace: workspace}}
	if field := reflect.ValueOf(read).Elem().FieldByName("pointPolicyNeutral"); field.IsValid() {
		*(*bool)(unsafe.Pointer(field.UnsafeAddr())) = true
	}
	return context.WithValue(ContextWithActor(t.Context(), actor), issuePointWritePolicyKey{}, read)
}

func TestIssueFamilyContentionProbe(t *testing.T) {
	const servers, updates, families, children, rounds = 4, 200, 8, 4, 3
	f, _, workspace := coldIncrementalFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("one writer")
	}
	actor, token := f.data.Viewer, ""
	if familyMember != nil {
		actor, token = familyMember(t, f)
	}
	states := []domain.WorkflowState{{}, {ID: "family-state", Name: "Next", Type: "started", Position: 90}}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.families", "", nil, func(data *domain.Bootstrap) error {
		team, now := data.Teams[0], time.Now().UTC()
		states[0], states[1].TeamID = data.States[0], team.ID
		data.States = append(data.States, states[1])
		add := func(id string, number int, parent *string) *domain.Issue {
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, number), Number: number, Title: "Original", Team: team, State: states[0], Creator: actor, SubscriberIDs: []string{}, ParentID: parent, CreatedAt: now, UpdatedAt: now})
			return &data.Issues[len(data.Issues)-1]
		}
		for i := range families {
			id := fmt.Sprintf("fam-%d", i)
			parent := domain.Issue{}
			for c := range children {
				parent.SubIssueIDs = append(parent.SubIssueIDs, add(fmt.Sprintf("%s-%d", id, c), 9101+i*10+c, &id).ID)
			}
			add(id, 9100+i*10, nil).SubIssueIDs = parent.SubIssueIDs
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	contexts, views := map[string][servers]context.Context{}, [servers]*SQLiteStore{}
	for w := range servers {
		views[w] = coldIncrementalReloadedView(t, f, workspace)
	}
	for w := range servers {
		set := func(name string, ctx context.Context) {
			all := contexts[name]
			all[w] = ctx
			contexts[name] = all
		}
		set("plain", ContextWithActor(t.Context(), actor))
		set("policy", familyPolicy(t, views[w], workspace, actor))
		if familyAuthority != nil {
			set("row", familyAuthority(t, views[w], workspace, actor, token))
		}
	}
	reported := map[string]bool{}
	deadlocksSoFar := func() (count int64) {
		if f.dialect == "mysql" {
			_ = f.db.QueryRowContext(t.Context(), `SELECT count FROM information_schema.INNODB_METRICS WHERE name='lock_deadlocks'`).Scan(&count)
		}
		return
	}
	run := func(parentWriter, childWriter string, processes, spread, round int) {
		type tally struct{ hit, reruns, failed int }
		var mu sync.Mutex
		var wg sync.WaitGroup
		counts, latencies, failure := map[bool]*tally{true: {}, false: {}}, []time.Duration{}, error(nil)
		before, began := deadlocksSoFar(), time.Now()
		for w := range servers {
			wg.Go(func() {
				random := rand.New(rand.NewPCG(uint64(w+1), uint64(round)))
				parentEdit, server := w%2 == 0, w%processes
				childState := strings.HasSuffix(childWriter, "State")
				ctx := contexts[strings.TrimSuffix(childWriter, "State")][server]
				if parentEdit {
					ctx = contexts[parentWriter][server]
				}
				for k := range updates {
					id, state := fmt.Sprintf("fam-%d", random.IntN(spread)), states[random.IntN(2)]
					title := fmt.Sprintf("edit %s %d %d %d", childWriter, round, w, k)
					scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}
					if parentEdit {
						scope = IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: &state.ID}}
					} else {
						if childState {
							scope = IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: &state.ID}}
						}
						// The request handler passes the parent it has read.
						if known := reflect.ValueOf(&scope).Elem().FieldByName("KnownParentID"); known.IsValid() {
							known.SetString(id)
						}
						id = fmt.Sprintf("%s-%d", id, random.IntN(children))
					}
					start := time.Now()
					traced, trace := newMutationTrace(ctx, start)
					_, err := views[server].UpdateIssueRecord(traced, workspace, id, nil, scope, func(_ *domain.Bootstrap, issue *domain.Issue) error {
						if !parentEdit && !childState {
							issue.Title = title
							return nil
						}
						if issue.State.ID == state.ID {
							return ErrNoMutation
						}
						issue.State = state
						return nil
					})
					took, again := time.Since(start), 0
					for _, stage := range trace.stages {
						if stage.name == "deadlock-retry" {
							again++
						}
					}
					mu.Lock()
					count := counts[parentEdit]
					count.reruns += again
					if again > 0 || databaseDeadlock(err) {
						count.hit++
					}
					if err != nil {
						count.failed++
						failure = err
					}
					latencies = append(latencies, took)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		slices.Sort(latencies)
		p, c, half := counts[true], counts[false], servers/2*updates
		text := fmt.Sprintf("%s parent:%s child:%s processes:%d families:%d round:%d | deadlocks %d | parent hit %d reruns %d failed %d of %d | child hit %d reruns %d failed %d of %d | p50 %.0f p99 %.0f ms %.0f/s", f.dialect, parentWriter, childWriter, processes, spread, round,
			deadlocksSoFar()-before, p.hit, p.reruns, p.failed, half, c.hit, c.reruns, c.failed, half,
			latencies[len(latencies)/2].Seconds()*1000, latencies[len(latencies)*99/100].Seconds()*1000, float64(len(latencies))/time.Since(began).Seconds())
		if failure != nil {
			text += fmt.Sprintf(" | %.120v", failure)
		}
		t.Error(text)
		// The last deadlock MySQL saw: the rows each side holds and wants.
		pair := parentWriter + childWriter
		if f.dialect != "mysql" || p.hit+c.hit == 0 || reported[pair] {
			return
		}
		reported[pair] = true
		var kind, name, status string
		if err := f.db.QueryRowContext(t.Context(), `SHOW ENGINE INNODB STATUS`).Scan(&kind, &name, &status); err != nil {
			t.Errorf("innodb status: %v", err)
			return
		}
		_, status, _ = strings.Cut(status, "LATEST DETECTED DEADLOCK")
		status, _, _ = strings.Cut(status, "\nTRANSACTIONS\n")
		for line := range strings.Lines(status) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "***") || strings.HasPrefix(line, "RECORD LOCKS") || strings.HasPrefix(line, "0: len") || strings.HasPrefix(line, "1: len") || strings.HasPrefix(line, "SELECT") || strings.HasPrefix(line, "UPDATE") || strings.HasPrefix(line, "INSERT") {
				t.Errorf("%s: %.260s", pair, line)
			}
		}
	}
	for round := range rounds {
		run("row", "plain", servers, 1, round)
		run("plain", "row", servers, 1, round)
		run("policy", "policy", servers, 1, round)
		run("plain", "plain", servers, 1, round)
		run("row", "row", servers, 1, round)
		run("row", "plainState", servers, 1, round)
	}
}
