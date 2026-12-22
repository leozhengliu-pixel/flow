package main

import (
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// TestTypedAggregatePublicationsMatchLegacy: for the fixed scenario, with a
// subscribed webhook so previous values are built too, every typed
// resolution finds the record the legacy resolution found, and every typed
// publication's previous values and realtime payload are byte-identical to
// the ones the legacy resolution produces.
func TestTypedAggregatePublicationsMatchLegacy(t *testing.T) {
	f := newAggregateBudgetFixture(t)
	f.repo.SetWebhookSink(func(string, domain.DomainEvent) {})
	t.Cleanup(func() { f.repo.SetWebhookSink(nil) })
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.owner)), f.workspace, "test.aggregate_budget_webhook", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "webhook_budget", Enabled: true, URL: "https://example.test/hook"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, step := range f.steps(t) {
		matched, diffs := 0, []string{}
		stop := store.CheckAggregateRefsForTesting(func(diff string) {
			if diff == "" {
				matched++
			} else {
				diffs = append(diffs, diff)
			}
		})
		f.run(t, step)
		stop()
		total += matched
		t.Logf("%s: %d typed resolutions and publications matched the legacy ones", step.name, matched)
		for _, diff := range diffs {
			t.Errorf("%s: %s", step.name, diff)
		}
	}
	if total == 0 {
		t.Fatal("the scenario made no typed resolution")
	}
}
