//go:build !loadtest

package coordination

import (
	"context"
	"time"
)

// Workspace-lock statistics exist only in load-test builds
// (workspace_lock_stats.go).
type workspaceLockStats struct{}

func workspaceLockStatsFor(context.Context, string) workspaceLockStats { return workspaceLockStats{} }

func (workspaceLockStats) noteWait(time.Time, bool, error) time.Time { return time.Time{} }
func (workspaceLockStats) noteHold(time.Time)                        {}
