package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestIssueCandidateCost measures just the candidate statement, through
// consumption of the result. The handler breakdown is a separate direct
// call. Each corpus gets an empty database so neither index contains the
// other corpus or its deleted documents.
func TestIssueCandidateCost(t *testing.T) {
	name, _, _ := strings.Cut(flag.Lookup("test.run").Value.String(), "/")
	switch name {
	case t.Name(), "^" + t.Name() + "$", "^(" + t.Name() + ")$":
	default:
		t.Skip("select TestIssueCandidateCost by name")
	}
	useProductionAggregateLookups(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	for _, corpus := range []string{"r", "z"} {
		if !t.Run(corpus, func(t *testing.T) {
			cfg := metadataPrepareDatabase(t)
			cfg.MaxOpenConns, cfg.MaxIdleConns = 0, 0
			repo := openScaleServerTestStore(t, cfg)
			db, search, pools := candidatePools(repo, cfg.Driver)
			f := resourceAccessScaleFixture(t, repo)
			// metadataPrepareDatabase owns the entire scratch database.
			defer func() { f.resources.users, f.resources.workspaces = nil, nil }()
			readers := map[string]domain.User{}
			for _, role := range []string{"admin", "member"} {
				readers[role] = candidateReader(t, ctx, f, role)
			}
			seedCandidateCost(t, ctx, f, db, corpus)
			if cfg.Driver == "sqlite" && search != db.DB {
				// Reopen the WAL readers with the statistics just written.
				search.SetMaxIdleConns(0)
				search.SetMaxIdleConns(search.Stats().MaxOpenConnections)
			}
			for _, role := range []string{"member", "admin"} {
				t.Run(role, func(t *testing.T) {
					user := readers[role]
					data, access, err := repo.IssueQueryAccess(ctx, f.data.Workspace.URLKey, user.ID)
					personalCheck(t, err)
					if data.ViewerRole != role || len(data.Teams) != 30 || len(access.VisibleTeamIDs) != 27 || access.Admin {
						t.Fatalf("role=%s teams=%d visible=%d unrestricted=%t", data.ViewerRole, len(data.Teams), len(access.VisibleTeamIDs), access.Admin)
					}
					for _, caller := range []string{"semantic", "triage", "similar"} {
						t.Run(caller, func(t *testing.T) {
							label := fmt.Sprintf("db=%s corpus=%s role=%s caller=%s", cfg.Driver, corpus, role, caller)
							product := candidateCaller(t, ctx, f, user, caller, pools, label)
							old := candidatePerTermStatement(t, db, product)
							measureCandidateShapes(t, ctx, scaleDB{search, cfg.Driver}, [2]candidateStatement{old, product}, label)
						})
					}
				})
			}
		}) {
			return
		}
	}
}

type candidateSample struct {
	elapsed, checkout time.Duration
	lists             [][]byte
	handlers          map[string]int64
	err               error
}

func candidateFetch(ctx context.Context, conn *sql.Conn, s candidateStatement) ([][]byte, error) {
	rows, err := conn.QueryContext(ctx, s.query, s.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lists [][]byte
	for rows.Next() {
		var list, body []byte
		var description string
		if err := rows.Scan(&list, &body, &description); err != nil {
			return nil, err
		}
		lists = append(lists, list)
	}
	return lists, rows.Err()
}

func candidateWave(ctx context.Context, db scaleDB, s candidateStatement, readers int, counters bool) []candidateSample {
	samples := make([]candidateSample, readers)
	var ready, done sync.WaitGroup
	release := make(chan struct{})
	ready.Add(readers)
	for i := range samples {
		done.Go(func() {
			ready.Done()
			<-release
			start := time.Now()
			conn, err := db.Conn(ctx)
			sample := &samples[i]
			sample.checkout = time.Since(start)
			if err != nil {
				sample.err = err
				return
			}
			defer conn.Close()
			var before map[string]int64
			if counters {
				before, sample.err = candidateHandlers(ctx, conn)
				if sample.err != nil {
					return
				}
			}
			sample.lists, sample.err = candidateFetch(ctx, conn, s)
			sample.elapsed = time.Since(start)
			if counters && sample.err == nil {
				sample.handlers, sample.err = candidateHandlers(ctx, conn)
				for name := range sample.handlers {
					sample.handlers[name] -= before[name]
				}
			}
		})
	}
	ready.Wait()
	close(release)
	done.Wait()
	return samples
}

func candidateIDs(t *testing.T, lists [][]byte) []string {
	t.Helper()
	ids := make([]string, len(lists))
	for j, list := range lists {
		var id struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(list, &id); err != nil || id.ID == "" {
			t.Fatalf("invalid candidate at %d: %v", j, err)
		}
		ids[j] = id.ID
	}
	return ids
}

// Alternate old and product SQL in pairs of rounds (A C C A).
// Decode IDs only after all readers stop.
func measureCandidateShapes(t *testing.T, ctx context.Context, db scaleDB, shapes [2]candidateStatement, label string) {
	t.Helper()
	const rounds = 16
	var want []string
	for _, readers := range []int{1, 8} {
		var work [2]string
		if db.driver != "mysql" {
			for i, shape := range shapes {
				work[i] = candidateWork(t, ctx, db, shape)
			}
		}
		var elapsed, checkout, sqlTimes [2][]time.Duration
		for round := 0; round <= rounds; round++ {
			order := [2]int{0, 1}
			if round > 0 && round%2 == 0 {
				slices.Reverse(order[:])
			}
			for _, i := range order {
				counters := round == 0 && db.driver == "mysql"
				samples := candidateWave(ctx, db, shapes[i], readers, counters)
				if counters {
					work[i] = candidateHandlerWork(samples)
				}
				for reader, sample := range samples {
					if sample.err != nil {
						t.Fatalf("%s readers=%d round=%d shape=%c reader=%d: %v", label, readers, round, "AC"[i], reader, sample.err)
					}
					ids := candidateIDs(t, sample.lists)
					if want == nil {
						if len(ids) == 0 {
							t.Fatalf("%s empty baseline", label)
						}
						want = ids
					}
					if !slices.Equal(ids, want) {
						j := 0
						for j < min(len(ids), len(want)) && ids[j] == want[j] {
							j++
						}
						t.Fatalf("%s readers=%d round=%d shape=%c reader=%d first difference at %d (got %d IDs, want %d)", label, readers, round, "AC"[i], reader, j, len(ids), len(want))
					}
					if round != 0 {
						elapsed[i] = append(elapsed[i], sample.elapsed)
						checkout[i] = append(checkout[i], sample.checkout)
						sqlTimes[i] = append(sqlTimes[i], sample.elapsed-sample.checkout)
					}
				}
			}
		}
		for i, durations := range elapsed {
			n := len(durations)
			slices.Sort(durations)
			slices.Sort(checkout[i])
			slices.Sort(sqlTimes[i])
			p50, p95 := (50*n-1)/100, (95*n-1)/100
			t.Logf("%s readers=%d shape=%c rounds=%d n=%d p50_us=%d p95_us=%d checkout_p50_us=%d checkout_p95_us=%d sql_p50_us=%d sql_p95_us=%d statements=%d statements_per_read=1 ids=%d %s",
				label, readers, "AC"[i], rounds, n, durations[p50].Microseconds(), durations[p95].Microseconds(), checkout[i][p50].Microseconds(), checkout[i][p95].Microseconds(),
				sqlTimes[i][p50].Microseconds(), sqlTimes[i][p95].Microseconds(), n, len(want), work[i])
		}
	}
}
