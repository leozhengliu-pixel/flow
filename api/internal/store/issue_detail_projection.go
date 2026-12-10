package store

import (
	"context"
	"errors"
	"slices"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Keep picker and navigation metadata, but load resource bodies on their own
// detail routes. Issue history/body already have paged record endpoints.
func IssueDetailBootstrapProjection(data *domain.Bootstrap) {
	data.ResourceDetailsOmitted = true
	for index := range data.Projects {
		data.Projects[index] = ProjectListProjection(data.Projects[index])
	}
	for index := range data.Documents {
		doc := &data.Documents[index]
		doc.Content, doc.ContentState = "", ""
		doc.ContentData, doc.Revisions = nil, nil
	}
	data.Comments = map[string][]domain.Comment{}
	data.Activities = map[string][]domain.ActivityEvent{}
	data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
	data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
	data.ProviderJobs = nil
}

// ResourceBodyPreviewRunes bounds the description and content previews the
// paged issue bootstrap sends in place of the bodies.
const ResourceBodyPreviewRunes = 400

// ResourceBodyChunks streams a body string of the data being projected. A
// bounded read's body fields hold identity tokens, not the text: its
// StreamString reads the text. Nil reads the strings as they are.
type ResourceBodyChunks func(context.Context, string, func([]byte) error) error

// PagedIssueBootstrapBodies leaves project descriptions and document bodies
// out of the paged issue bootstrap. They are most of a large workspace's
// metadata and only the project overview and the document page show them;
// those load them from the project's record read (POST /api/sync/batch) and
// the document read (GET /api/documents/{id}). Each copy is marked so a later
// full copy (a realtime event, a record read) replaces it, and carries a
// short preview for the places that show the start of the body.
//
// The slices are copied first: a resident read's Data shares them with the
// workspace's cached image, which other readers keep using.
func PagedIssueBootstrapBodies(ctx context.Context, data *domain.Bootstrap, chunks ResourceBodyChunks) error {
	data.Projects, data.Documents = slices.Clone(data.Projects), slices.Clone(data.Documents)
	for index := range data.Projects {
		project := &data.Projects[index]
		if project.Description == "" && len(project.DescriptionRevisions) == 0 {
			continue
		}
		if project.Summary == "" && project.Description != "" {
			preview, err := resourceBodyPreview(ctx, project.Description, chunks)
			if err != nil {
				return err
			}
			project.DescriptionPreview = preview
		}
		project.Description, project.DescriptionRevisions, project.DescriptionOmitted = "", nil, true
	}
	for index := range data.Documents {
		doc := &data.Documents[index]
		if doc.Content == "" && doc.ContentState == "" && len(doc.ContentData) == 0 && len(doc.Revisions) == 0 {
			continue
		}
		if doc.Content != "" {
			preview, err := resourceBodyPreview(ctx, doc.Content, chunks)
			if err != nil {
				return err
			}
			doc.ContentPreview = preview
		}
		doc.Content, doc.ContentState = "", ""
		doc.ContentData, doc.Revisions, doc.ContentOmitted = nil, nil, true
	}
	return ctx.Err()
}

var errResourceBodyPreviewFull = errors.New("resource body preview is full")

// The preview is always a new string: bounded encoders recognise body
// strings by their backing memory, and a prefix would share the body's.
func resourceBodyPreview(ctx context.Context, body string, chunks ResourceBodyChunks) (string, error) {
	const limit = ResourceBodyPreviewRunes * utf8.UTFMax
	if chunks == nil {
		chunks = func(_ context.Context, value string, visit func([]byte) error) error {
			return visit([]byte(value[:min(len(value), limit)]))
		}
	}
	prefix := make([]byte, 0, limit)
	err := chunks(ctx, body, func(chunk []byte) error {
		prefix = append(prefix, chunk[:min(len(chunk), limit-len(prefix))]...)
		if len(prefix) == limit {
			return errResourceBodyPreviewFull
		}
		return nil
	})
	if err != nil && !errors.Is(err, errResourceBodyPreviewFull) {
		return "", err
	}
	count := 0
	for index := range string(prefix) {
		if count == ResourceBodyPreviewRunes {
			prefix = prefix[:index]
			break
		}
		count++
	}
	// A cut inside the last rune leaves an incomplete sequence.
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return string(prefix), nil
}
