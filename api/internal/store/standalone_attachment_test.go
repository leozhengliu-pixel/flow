package store

import (
	"context"
	"testing"

	"flow/api/internal/domain"
)

func TestStandaloneDocumentAttachment(t *testing.T) {
	checkStandaloneWrite(t, 1, 7, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		_, view, ws, _ := seedAttachmentFence(t, f.scaleFixture, f.view, f.ws)
		return func(ctx context.Context) error {
			ctx = WithDocumentAttachmentAuthority(ctx, f.data.Workspace.ID, f.data.Viewer.ID, f.token)
			return view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, "new-file", func(data *domain.Bootstrap) error { return appendFencedFile(t, data, "new-file") })
		}
	})
}
