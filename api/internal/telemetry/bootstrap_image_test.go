package telemetry

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Each resident image outcome of a bootstrap reaches the slow-request event
// and the trace root as constant labels, sizes and durations; values outside
// the enumerations or a collection list that is not names and numbers are
// dropped.
func TestBootstrapImageAttributes(t *testing.T) {
	r, err := New(Options{Enabled: true, SlowRequest: time.Millisecond, Routes: []string{"/api/issue-records/bootstrap"},
		Targets: [3]Target{logs: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Stage recording runs only while a recorder is started.
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	outcomes := map[string]BootstrapImageSample{
		"hit":       {Lookup: "hit", Build: "skipped", Served: "resident", ImageBytes: 1 << 20, BudgetBytes: 32 << 20, Projection: time.Millisecond},
		"build":     {Lookup: "miss", Build: "built", BuildScope: "bootstrap", BuildCause: "cold", Served: "resident", ImageBytes: 1 << 20, BudgetBytes: 32 << 20, Wait: 3 * time.Millisecond, Decode: 2 * time.Millisecond, Collections: "projects=1048576B/2ms"},
		"oversize":  {Lookup: "miss", Build: "built", Refusal: "oversize", Served: "bounded", ImageBytes: 800 << 20, BudgetBytes: 358 << 20, Decode: time.Second, Collections: "projects=838860800B/1000ms,documents=1024B/1ms"},
		"skip":      {Lookup: "known_oversize", Build: "skipped", Refusal: "oversize", Served: "bounded", ImageBytes: 800 << 20, BudgetBytes: 358 << 20},
		"deadline":  {Lookup: "miss", Build: "shared", Refusal: "deadline", Served: "bounded", BudgetBytes: 358 << 20, Wait: 2 * time.Second},
		"disabled":  {Lookup: "disabled", Build: "skipped", Refusal: "disabled", Served: "bounded"},
		"unchecked": {Lookup: "someone@example.com", Served: "bounded", Collections: "projects=1B/1ms secret"},
	}
	for name, sample := range outcomes {
		ctx := r.BeginRequest(t.Context(), "/api/issue-records/bootstrap", "GET")
		ctx, trace := WithBootstrapImage(ctx)
		if BootstrapImageFrom(ctx) != trace {
			t.Fatal("the trace is not on the context")
		}
		trace.Set(func(s *BootstrapImageSample) { *s = sample })
		RecordKind(ctx, BootstrapProjection, sample.Served, time.Now(), time.Millisecond)
		ctx.Value(requestKey{}).(*request).start = time.Now().Add(-time.Second)
		r.EndRequest(ctx, 200, false, 0)
		slow := <-r.eventQueue
		attributes := map[string]string{}
		text := fmt.Sprint(r.logData([]event{slow}))
		root := strings.Join(func() []string {
			out := []string{}
			for _, attribute := range slow.trace.bootstrapImage.attrs() {
				out = append(out, attribute.Key+"="+attribute.Value.String())
				attributes[attribute.Key] = attribute.Value.String()
			}
			return out
		}(), " ")
		if !strings.Contains(text, "flow.stage.bootstrap.projection_us") || !strings.Contains(text, "flow.bootstrap.image.budget_bytes") {
			t.Fatalf("%s: slow event lacks the bootstrap image: %s", name, text)
		}
		for key, want := range map[string]string{
			"flow.bootstrap.image.lookup": sample.Lookup, "flow.bootstrap.image.build": sample.Build,
			"flow.bootstrap.image.scope": sample.BuildScope, "flow.bootstrap.image.cause": sample.BuildCause,
			"flow.bootstrap.image.refusal": sample.Refusal, "flow.bootstrap.served": sample.Served,
		} {
			got, present := attributes[key]
			switch {
			case name == "unchecked" && key == "flow.bootstrap.image.lookup":
				if present {
					t.Fatalf("an unknown lookup value was exported: %s", root)
				}
			case want == "":
				if present {
					t.Fatalf("%s: empty %s exported: %s", name, key, root)
				}
			case !strings.Contains(got, want) || !strings.Contains(text, want):
				t.Fatalf("%s: %s=%q, want %q (%s)", name, key, got, want, root)
			}
		}
		if collections, present := attributes["flow.bootstrap.image.collections"]; (sample.Collections != "" && name != "unchecked") != present ||
			present && !strings.Contains(collections, sample.Collections) {
			t.Fatalf("%s: collections %q from %q", name, collections, sample.Collections)
		}
		timing := sample.ServerTiming()
		if !strings.HasPrefix(timing, "bootstrap-image;desc=") || !strings.Contains(timing, "budget=") ||
			sample.Refusal != "" && !strings.Contains(timing, "refusal="+sample.Refusal) || strings.Contains(timing, "@") || strings.Contains(timing, "secret") {
			t.Fatalf("%s: Server-Timing %q", name, timing)
		}
	}
	if (BootstrapImageSample{}).ServerTiming() != "" || len((BootstrapImageSample{}).attrs()) != 0 {
		t.Fatal("a request without a bootstrap image reported one")
	}
}
