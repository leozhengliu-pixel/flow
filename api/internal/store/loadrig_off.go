//go:build !loadtest

package store

import "testing"

// Only the load rig and store tests read the lock histogram, reload
// placement and per-route snapshot costs.
func collectColdGateMetrics() bool { return testing.Testing() }
