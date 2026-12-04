package main

import "testing"

// Pin the resource permissions and field redaction across journal epochs.
func TestScalePermissionDifferentialPermission(t *testing.T) {
	for _, mode := range []string{"shadow", "on", "off"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_JOURNAL", mode)
			TestScaleResourceAccessGolden(t)
		})
	}
}

func TestScaleQueuedAndReplayRevocationPermission(t *testing.T) {
	TestScaleResourceReadHandoffRevocation(t)
}

func TestScalePeerCompatibilityPermission(t *testing.T) {
	TestScaleResourceAccessPeerRevocation(t)
}

func TestScaleSharedEpochKeepsPrincipalScopes(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "on"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_JOURNAL", mode)
			TestScalePermissionDifferentialEventSource(t)
			TestScaleAPIDocumentProjectionMatchesLegacy(t)
		})
	}
}
