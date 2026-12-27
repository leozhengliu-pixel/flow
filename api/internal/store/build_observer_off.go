//go:build !loadtest

package store

import (
	"context"
	"database/sql"
)

func beginBuildPoolTx(ctx context.Context, pool *sql.DB, options *sql.TxOptions) (*sql.Tx, error) {
	return pool.BeginTx(ctx, options)
}

func (b *residentImageBuilds) acquireReload(ctx context.Context, workspace, role string) (context.Context, func(), error) {
	return b.lockReload(ctx, workspace)
}

func (b *residentImageBuilds) tryReload(ctx context.Context, workspace, role string) (context.Context, func(), bool) {
	release, ok := b.tryLock(workspace)
	return ctx, release, ok
}

func observeDeltaRefusal(error, bool, bool) {}

func markBuildPhase(context.Context, string) {}

func withDiscussionBuild(ctx context.Context) context.Context { return ctx }

func reloadBuildRole(_ context.Context, role string) string { return role }
