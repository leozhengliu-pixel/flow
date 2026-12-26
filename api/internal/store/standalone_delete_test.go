package store

import (
	"context"
	"testing"
	"time"
)

func TestStandaloneDocumentDelete(t *testing.T) {
	checkStandaloneWrite(t, 1, 5, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		const id = "document_standalone_delete"
		now := time.Now().UTC()
		projectLinkWrite(t, projectLinkCreate(f.view, f.ws, id, nil, now))
		view := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
		return projectLinkDelete(view, f.ws, id, now.Add(time.Minute))
	})
}
