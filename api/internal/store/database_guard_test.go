package store

import (
	"fmt"
	"testing"

	"flow/api/internal/boundedcrdt"
)

func TestBoundedMetadataRuntimeGuardFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "unsupported runtime", err: fmt.Errorf("%w: Go 1.27", boundedcrdt.ErrRuntimeLayout), want: true},
		{name: "other coverage failure", err: fmt.Errorf("%w: missing journal", ErrBoundedMetadataCoverage), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := boundedMetadataRuntimeFallback(tc.err); got != tc.want {
				t.Fatalf("fallback=%t, want %t", got, tc.want)
			}
		})
	}
}
