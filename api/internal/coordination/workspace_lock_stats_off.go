//go:build !loadtest

package coordination

import (
	"context"
	"time"
)

// Workspace-lock statistics exist only in load-test builds
// (workspace_lock_stats.go).
type workspaceLockStats struct{}

func workspaceLockStatsFor(context.Context) workspaceLockStats { return workspaceLockStats{} }

func (workspaceLockStats) noteWait(time.Duration, bool, error) {}
func (workspaceLockStats) noteHold(time.Duration)              {}
