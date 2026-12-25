package store

import (
	"context"
	"time"
)

// WorkspaceReloadTrace measures a single reload for the load rig.
type WorkspaceReloadTrace struct {
	// Process-local identifier for the most recent load-rig slot request.
	BuildID        uint64
	RepairAdvanced bool // An attempt installed a snapshot or retained a newer private base.
	// Count the first failed predicate at each rejected delta. A local
	// displacement need not imply that the winner has full coverage.
	RaceNumbering, RaceScan, RaceInstall, RaceRevision          int
	RacePending, RaceHead, RaceBoundary                         int
	DeltaAttempts, DeltaRaces, FullAttempts                     int
	ProjectRecoveries                                           int
	ProjectReasons                                              uint32
	Fallback                                                    string
	BuildWait, DeltaBuild, FullBuild, InstallWait, LockedReload time.Duration
}

type workspaceReloadTraceKey struct{}

func WithWorkspaceReloadTrace(ctx context.Context, trace *WorkspaceReloadTrace) context.Context {
	return context.WithValue(ctx, workspaceReloadTraceKey{}, trace)
}

func workspaceReloadTrace(ctx context.Context) *WorkspaceReloadTrace {
	trace, _ := ctx.Value(workspaceReloadTraceKey{}).(*WorkspaceReloadTrace)
	return trace
}
