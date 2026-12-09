package main

import "testing"

// Pin the resource permissions and field redaction across journal epochs.
func TestScalePermissionDifferentialPermission(t *testing.T) {
	TestScaleResourceAccessGolden(t)
}

func TestScaleQueuedAndReplayRevocationPermission(t *testing.T) {
	TestScaleResourceReadHandoffRevocation(t)
}

func TestScalePeerCompatibilityPermission(t *testing.T) {
	TestScaleResourceAccessPeerRevocation(t)
}

func TestScaleSharedEpochKeepsPrincipalScopes(t *testing.T) {
	t.Run("source", TestScalePermissionDifferentialEventSource)
	t.Run("document", TestScaleAPIDocumentProjectionMatchesLegacy)
}
