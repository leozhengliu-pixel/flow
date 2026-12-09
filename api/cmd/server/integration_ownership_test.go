package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIntegrationEnvelopeFallbacksAndOwnership(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		service := &server{store: view}
		deep := `{"deep":` + strings.Repeat("[", 160) + `null` + strings.Repeat("]", 160)
		for index, test := range []struct {
			payload  json.RawMessage
			previous json.RawMessage
			want     []byte
		}{
			{nil, nil, nil}, {json.RawMessage{}, nil, nil}, {[]byte("null"), []byte("null"), []byte("null")},
			{[]byte(`{"id":"first","id":"last","n":9007199254740993,"x":1e-7}`), []byte(`{"body":"<>&\u2028"}`),
				[]byte(`{"id":"last","n":9007199254740992,"previousValues":{"body":"\u003c\u003e\u0026\u2028"},"x":1e-7}`)},
			{[]byte(`{"id":"valid"}`), []byte(`{"invalid"`), []byte(`{"id":"valid"}`)},
			{[]byte(`{"n":1e400,"n":2}`), []byte(`null`), []byte(`{"n":1e400,"n":2}`)},
			{[]byte(`[1,2]`), []byte(`{"unused":true}`), []byte(`[1,2]`)},
			{[]byte(`{"broken"`), []byte(`true`), []byte(`{"broken"`)},
			{[]byte(deep + `}`), []byte(`{"before":true}`), []byte(deep + `,"previousValues":{"before":true}}`)},
		} {
			t.Run(fmt.Sprint(index), func(t *testing.T) {
				delivery := domain.IntegrationDelivery{Payload: test.payload, PreviousValues: test.previous}
				payload, close, err := service.prepareBoundedIntegrationEnvelope(t.Context(), delivery)
				if close != nil {
					t.Cleanup(close)
				}
				if err != nil || close == nil || !bytes.Equal(payload, test.want) || (payload == nil) != (test.want == nil) {
					t.Fatalf("envelope=%q, want %q: %v", payload, test.want, err)
				}
				if view.MetadataWorkUsedForTesting() == 0 {
					t.Fatal("network result escaped output ownership")
				}
				payload = nil
				close()
				close()
				if view.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("fallback/decoded/encoded lifetimes leaked")
				}
			})
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, close, err := service.prepareBoundedIntegrationEnvelope(ctx, domain.IntegrationDelivery{
			Payload: json.RawMessage(`{"body":"pure"}`), PreviousValues: json.RawMessage(`{"before":true}`),
		})
		if close != nil {
			close()
		}
		if !errors.Is(err, context.Canceled) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("preclaim cancellation lost precedence or retained work", err)
		}
	}
}

// Both row layouts must deliver the original 16,711,732-byte envelope after
// a warm read or a SQL reload. Allow extra wall time on shared runners and
// check the process CPU of the retry, including SQLite's in-process work.
func TestIntegrationWorkerNearLimit(t *testing.T) {
	if integrationDeliveryPersistTimeout() != 5*time.Second {
		t.Fatal("production retry persistence deadline changed")
	}
	integrationDeliveryPersistOverride.Store(int64(10 * time.Minute))
	defer integrationDeliveryPersistOverride.Store(0)
	if raceDetector {
		deliveryWorker(t, []string{nearLimitSplit, nearLimitInline}, nil)
		t.Log("near-limit persistence CPU check skipped under the race detector")
		return
	}
	const rounds = 3
	type leg struct {
		mode   string
		reload bool
	}
	var samples [rounds]map[leg]time.Duration
	// The claim and outbound envelope warm the payload before each timed
	// retry. Keep the two sizes adjacent and alternate which runs first.
	for round := range samples {
		modes := []string{halfSizeSplit, nearLimitSplit, halfSizeInline, nearLimitInline}
		if round%2 != 0 {
			modes[0], modes[1] = modes[1], modes[0]
			modes[2], modes[3] = modes[3], modes[2]
		}
		cpu := make(map[leg]time.Duration)
		if !t.Run(fmt.Sprintf("round=%d", round+1), func(t *testing.T) {
			deliveryWorker(t, modes, func(mode string, reload bool, elapsed, used time.Duration) {
				t.Logf("near-limit persistence mode=%s reload=%t wall=%s cpu=%s", mode, reload, elapsed.Round(time.Millisecond), used)
				cpu[leg{mode, reload}] = used
			})
		}) {
			return
		}
		samples[round] = cpu
	}
	for _, reload := range []bool{false, true} {
		for _, layout := range []struct{ half, full string }{
			{halfSizeSplit, nearLimitSplit}, {halfSizeInline, nearLimitInline},
		} {
			var fullCPU [rounds]time.Duration
			var fractions [rounds]float64
			for round, cpu := range samples {
				half, full := cpu[leg{layout.half, reload}], cpu[leg{layout.full, reload}]
				if half <= 0 || full <= 0 {
					t.Fatalf("near-limit CPU missing (round=%d reload=%t %s): half=%s full=%s", round+1, reload, layout.full, half, full)
				}
				// The payload doubles. Allow 25% above twice the CPU, plus 250ms.
				fullCPU[round] = full
				fractions[round] = float64(full) / float64(5*half/2+250*time.Millisecond)
			}
			slices.Sort(fullCPU[:])
			slices.Sort(fractions[:])
			medianCPU, medianFraction := fullCPU[rounds/2], fractions[rounds/2]
			t.Logf("near-limit CPU median reload=%t mode=%s cpu=%s budget_fraction=%.4f", reload, layout.full, medianCPU, medianFraction)
			if medianCPU > 4*time.Second {
				t.Errorf("near-limit persistence median used %s CPU (reload=%t %s), want at most 4s", medianCPU, reload, layout.full)
			}
			if medianFraction > 1 {
				t.Errorf("near-limit persistence CPU exceeds 2.5x half-size CPU + 250ms (reload=%t %s): median budget fraction %.3f (samples %.3f)", reload, layout.full, medianFraction, fractions)
			}
		}
	}
}

type integrationOwnershipCoordinator func(context.Context, string, func() error) error

func (run integrationOwnershipCoordinator) WithWorkspaceLock(ctx context.Context, workspace string, apply func() error) error {
	return run(ctx, workspace, apply)
}

func TestResultAdmissionFailureBeforeRetryCommit(t *testing.T) {
	// On loaded CI the SQLite seed and claim took 12s and 19s. Reloading
	// that claim and preparing the retry then exhausted the production 5s
	// deadline before result admission could run. Use the near-limit test's
	// allowance so this checks admission and rollback independently of latency.
	integrationDeliveryPersistOverride.Store(int64(10 * time.Minute))
	t.Cleanup(func() { integrationDeliveryPersistOverride.Store(0) })
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace, id := f.data.Workspace.URLKey, idgen.New("sw228-denial-")
		payload, err := json.Marshal(map[string]string{
			"body": strings.Repeat("<>&", ((16<<20)-(64<<10))/18),
		})
		if err != nil {
			t.Fatal(err)
		}
		var requests atomic.Int32
		destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			requests.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer destination.Close()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw228_denial_seed", "", nil, func(data *domain.Bootstrap) error {
			data.Documents = nil
			data.WorkspaceSettings.HIPAACompliance = false
			data.IntegrationDeliveries = []domain.IntegrationDelivery{{
				ID: id, ConnectionID: id, EventType: "issue.updated", Status: "pending",
				Payload: payload, PreviousValues: json.RawMessage(`{"before":true}`),
			}}
			data.IntegrationConnections = []domain.IntegrationConnection{{
				ID: id, Provider: "fixture", Config: map[string]string{"deliveryURL": destination.URL},
			}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		var pressure *store.MetadataJSONRead
		defer func() {
			if pressure != nil {
				pressure.Close()
			}
		}()
		var before domain.Bootstrap
		var beforeEvents []domain.DomainEvent
		locks, pressureHeld := 0, 0
		view.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, apply func() error) error {
			locks++
			if key != workspace {
				t.Fatal("worker changed its workspace")
			}
			if locks == 2 {
				// Claim/network inputs have been released. The independent
				// owner leaves enough room for the retry profile, then
				// refuses its later exact result-encoding preflight.
				reloadDeliveryWorkspace(t, repo, workspace)
				before, _ = repo.WorkspaceMetadataFields(workspace, "integrationDeliveries", "integrationConnections")
				beforeEvents, err = repo.Events(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				usedBeforePressure := view.MetadataWorkUsedForTesting()
				pressure, err = view.BeginMetadataJSONRead(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := pressure.ReserveEncodedCopies(ctx, 36<<20); err != nil {
					t.Fatal("independent retry pressure failed before the callback", err)
				}
				pressureHeld = view.MetadataWorkUsedForTesting() - usedBeforePressure
			}
			return apply()
		}))
		defer view.SetWorkspaceCoordinator(nil)
		ctx, closeOutput := beginMetadataOutputReads(t.Context())
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer closeOutput()
		result, err := (&server{store: view, authDisabled: true}).processIntegrationDelivery(ctx, workspace, id)
		if !errors.Is(err, store.ErrMetadataWorkBudget) || locks != 2 || requests.Load() != 1 {
			t.Fatal("result preflight did not refuse the one retry attempt", err, locks, requests.Load())
		}
		if result.Attempts != 1 || len(result.Payload) <= 15<<20 {
			// This fixture starts at attempts zero; the captured failed
			// callback increment proves denial happened after result=*d.
			t.Fatal("denial happened before the result encoding preflight")
		}
		reloadDeliveryWorkspace(t, repo, workspace)
		after, _ := repo.WorkspaceMetadataFields(workspace, "integrationDeliveries", "integrationConnections")
		afterEvents, err := repo.Events(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if len(before.IntegrationDeliveries) != 1 || before.IntegrationDeliveries[0].Status != "delivering" ||
			before.IntegrationDeliveries[0].Attempts != 0 || len(beforeEvents) != 1 {
			t.Fatal("fixture did not capture the durable claimed preimage")
		}
		if !reflect.DeepEqual(before.IntegrationDeliveries, after.IntegrationDeliveries) ||
			!reflect.DeepEqual(before.IntegrationConnections, after.IntegrationConnections) ||
			!reflect.DeepEqual(beforeEvents, afterEvents) {
			t.Fatal("retry admission failure committed row, counters, timestamps or event")
		}
		if view.MetadataWorkUsedForTesting() <= pressureHeld {
			t.Fatal("failed callback result escaped its parent output lifetime")
		}
		result = domain.IntegrationDelivery{}
		closeOutput()
		if view.MetadataWorkUsedForTesting() != pressureHeld {
			t.Fatal("parent output close released independent pressure or retained native results")
		}
		pressure.Close()
		if view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("failed retry retained admission or decoded full metadata")
		}
	}
}
