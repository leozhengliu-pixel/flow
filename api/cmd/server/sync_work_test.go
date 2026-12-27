package main

import (
	"testing"

	"flow/api/internal/store"
)

type syncEncodingBarrier func()

func (b syncEncodingBarrier) MarshalJSON() ([]byte, error) {
	b()
	return []byte("null"), nil
}

func TestSyncReadPanicReleasesWork(t *testing.T) {
	for _, stage := range []string{"window", "encoding"} {
		t.Run(stage, func(t *testing.T) {
			f, workspace := routeTemperatureGuardFixture(t)
			s := &server{store: f.probe}
			held := 0
			run := func(barrier func()) (func(), error) {
				if stage == "encoding" {
					// The encoder calls the embedded method after reserving the response.
					_, release, err := s.marshalSyncJSON(t.Context(), struct{ syncEncodingBarrier }{barrier})
					return release, err
				}
				// The opening stamp precedes admission. The final check owns the window.
				ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
					if held > 0 && f.probe.MetadataWorkUsedForTesting() == held {
						barrier()
					}
				})
				read, err := f.probe.BeginResourceWindowRead(ctx, workspace, "", nil, "core")
				if err != nil {
					return nil, err
				}
				return read.Close, nil
			}
			release, err := run(func() {})
			if err != nil {
				t.Fatal(err)
			}
			held = f.probe.MetadataWorkUsedForTesting()
			release()
			if held == 0 || f.probe.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("expected the caller to own the reservation until close")
			}
			defer f.probe.SetMetadataWorkLimitForTesting(held)()
			got := recoveredValue(func() {
				release, err := run(func() {
					if used := f.probe.MetadataWorkUsedForTesting(); used != held {
						t.Fatalf("at barrier: reserved %d bytes, want %d", used, held)
					}
					panic(stage)
				})
				if release != nil {
					release()
				}
				t.Fatalf("missed %s barrier: %v", stage, err)
			})
			if got != stage {
				t.Fatalf("panic = %v, want %s", got, stage)
			}
			// With room for one read, the next caller must get the same allowance.
			release, err = run(func() {})
			if err != nil {
				t.Fatalf("next read refused with %d bytes still held: %v", f.probe.MetadataWorkUsedForTesting(), err)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != held {
				t.Errorf("caller owns %d bytes, want %d", used, held)
			}
			release()
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("close left %d bytes reserved", used)
			}
		})
	}
}
