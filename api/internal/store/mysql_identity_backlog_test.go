//go:build loadtest

package store

import (
	"context"
	"time"
)

func init() {
	identityBacklog = func(f identityPlanFixture) identityProbe {
		return identityProbe{name: "backlog", background: true, match: "queue_window", run: func(ctx context.Context) error {
			_, err := f.SamplePostCommitBacklog(ctx, f.key, time.Now())
			return err
		}}
	}
}
