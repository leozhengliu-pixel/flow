package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScalePortfolioRoutesSelectRecordScope(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"project", "initiative"} {
		if got := projectRecordScope(ctx, kind, "comment", "target", nil); got == ctx {
			t.Fatalf("missing %s comment scope", kind)
		}
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		request.SetPathValue("id", "target")
		projectRecordHandler(kind, "comment", func(_ http.ResponseWriter, current *http.Request) {
			if current.Context() == request.Context() {
				t.Fatalf("missing %s route scope", kind)
			}
		})(httptest.NewRecorder(), request)
	}
}
