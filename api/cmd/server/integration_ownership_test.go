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
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		service := &server{store: view}
		for index, test := range []struct {
			payload  json.RawMessage
			previous json.RawMessage
		}{
			{nil, nil}, {json.RawMessage{}, nil}, {[]byte("null"), []byte("null")},
			{[]byte(`{"id":"first","id":"last","n":9007199254740993,"x":1e-7}`), []byte(`{"body":"<>&\u2028"}`)},
			{[]byte(`{"id":"valid"}`), []byte(`{"invalid"`)},
			{[]byte(`{"n":1e400,"n":2}`), []byte(`null`)},
			{[]byte(`[1,2]`), []byte(`{"unused":true}`)},
			{[]byte(`{"broken"`), []byte(`true`)},
			{[]byte(`{"deep":` + strings.Repeat("[", 160) + `null` + strings.Repeat("]", 160) + `}`), []byte(`{"before":true}`)},
		} {
			t.Run(fmt.Sprint(index), func(t *testing.T) {
				delivery := domain.IntegrationDelivery{Payload: test.payload, PreviousValues: test.previous}
				want := integrationDeliveryPayload(delivery)
				payload, close, err := service.prepareBoundedIntegrationEnvelope(t.Context(), delivery)
				if err != nil || !bytes.Equal(payload, want) || (payload == nil) != (want == nil) {
					t.Fatal("legacy envelope fallback, null/empty or numeric behavior changed", err)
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

// TestIntegrationWorkerNearLimit delivers a 16,711,695-byte
// payload (16,711,732-byte envelope) through the literal and bounded workers.
//
// The background retry write runs under the production 5s deadline in both
// workers. That deadline is environment-bound for this witness: on a loaded
// development machine the literal split-row write alone took 3.8-29s wall
// (it missed the deadline at 5.004s), almost all of it in the record journal's
// catalog summary, which re-reads the 16 MiB row in 16 KiB SUBSTR pieces. The
// deadline is therefore lifted here (one shared value, asserted unchanged) and
// both workers must still succeed with identical outputs.
//
// Both bounded shapes should cost about as much CPU as the ordinary literal
// split-row write. The inline path also has a ceiling against its own literal
// write, which skips the catalog summary and costs less on some dialects.
// CPU covers JSON scans within already allocated buffers as well as database
// driver work, including SQLite's in-process row reads.
func TestIntegrationWorkerNearLimit(t *testing.T) {
	if integrationDeliveryPersistTimeout() != 5*time.Second {
		t.Fatal("production retry persistence deadline changed")
	}
	integrationDeliveryPersistOverride.Store(int64(10 * time.Minute))
	defer integrationDeliveryPersistOverride.Store(0)
	const (
		split  = "near-limit-no-shadow-split"
		inline = "near-limit-no-shadow-inline"
		rounds = 3
	)
	modes := []string{split, inline}
	if raceDetector {
		deliveryWorker(t, modes, false, nil)
		t.Log("near-limit persistence CPU check skipped under the race detector")
		return
	}
	type leg struct {
		bounded bool
		mode    string
		reload  bool
	}
	var samples [rounds]map[leg]time.Duration
	// The claim and envelope warm the same payload and write machinery before
	// each timed retry. Pair adjacent literal and bounded legs and alternate
	// which runs first to reduce ordering effects.
	for round := range samples {
		cpu := make(map[leg]time.Duration)
		if !t.Run(fmt.Sprintf("round=%d", round+1), func(t *testing.T) {
			deliveryWorker(t, modes, round%2 != 0, func(bounded bool, mode string, reload bool, elapsed, used time.Duration) {
				t.Logf("near-limit persistence bounded=%t mode=%s reload=%t wall=%s cpu=%s", bounded, mode, reload, elapsed.Round(time.Millisecond), used)
				cpu[leg{bounded, mode, reload}] = used
			})
		}) {
			return
		}
		samples[round] = cpu
	}
	// Ten local SQLite runs put the median bounded/literal split ratios at
	// 0.99-1.03x across both shapes and reloads. One inline sample reached
	// 99% of the 1.25x + 250ms budget, so judge the median fraction of the
	// existing budget. Keep the separate inline ceiling for cheaper literal
	// inline writes on external databases.
	for _, reload := range []bool{false, true} {
		literalSplit, literalInline := leg{false, split, reload}, leg{false, inline, reload}
		boundedSplit, boundedInline := leg{true, split, reload}, leg{true, inline, reload}
		for _, check := range []struct {
			name           string
			used, baseline leg
			factor         float64
			slack          time.Duration
		}{
			{"split/split", boundedSplit, literalSplit, 1.25, 250 * time.Millisecond},
			{"inline/split", boundedInline, literalSplit, 1.25, 250 * time.Millisecond},
			{"inline/inline", boundedInline, literalInline, 4, time.Second},
		} {
			var ratios, margins [rounds]float64
			for round, cpu := range samples {
				used, baseline := cpu[check.used], cpu[check.baseline]
				if used <= 0 || baseline <= 0 {
					t.Fatalf("near-limit persistence CPU missing (round=%d reload=%t %s): %s vs %s", round+1, reload, check.name, used, baseline)
				}
				ratios[round] = float64(used) / float64(baseline)
				budget := time.Duration(float64(baseline)*check.factor) + check.slack
				margins[round] = float64(used) / float64(budget)
			}
			slices.Sort(ratios[:])
			slices.Sort(margins[:])
			median := margins[rounds/2]
			t.Logf("near-limit CPU median reload=%t comparison=%s ratio=%.4f budget_fraction=%.4f", reload, check.name, ratios[rounds/2], median)
			if median > 1 {
				t.Errorf("bounded near-limit persistence CPU exceeds its margin (reload=%t %s): median %.3fx of %.2fx + %s budget (samples %.3f)",
					reload, check.name, median, check.factor, check.slack, margins)
			}
		}
	}
}

type integrationOwnershipCoordinator func(context.Context, string, func() error) error

func (run integrationOwnershipCoordinator) WithWorkspaceLock(ctx context.Context, workspace string, apply func() error) error {
	return run(ctx, workspace, apply)
}

func TestResultAdmissionFailureBeforeRetryCommit(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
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
		if err := repo.MutateWorkspace(t.Context(), workspace, "scale_p21.sw228_denial_seed", "", nil, func(data *domain.Bootstrap) error {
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
				deliveryWorkerReloadOracle(t, repo, workspace)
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
		deliveryWorkerReloadOracle(t, repo, workspace)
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
