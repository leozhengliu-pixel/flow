package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScalePortfolioScopeHydrationGate(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"project", "initiative"} {
		for _, hydration := range []string{"off", "on"} {
			t.Setenv("FLOW_RECORD_HYDRATION", hydration)
			got := projectRecordScope(ctx, kind, "comment", "target", nil)
			enabled := hydration == "on"
			if (got != ctx) != enabled {
				t.Fatalf("family=%s hydration=%s: scope enabled=%t", kind, hydration, got != ctx)
			}
			request := httptest.NewRequest(http.MethodPost, "/", nil)
			request.SetPathValue("id", "target")
			projectRecordHandler(kind, "comment", func(_ http.ResponseWriter, current *http.Request) {
				if (current.Context() != request.Context()) != enabled {
					t.Fatalf("route scope enabled=%t, want %t", current.Context() != request.Context(), enabled)
				}
			})(httptest.NewRecorder(), request)
		}
	}
}
