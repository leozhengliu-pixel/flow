package store

import (
	"context"
	"errors"
	"regexp"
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
		if err := omitProjectBody(ctx, &data.Projects[index], chunks); err != nil {
			return err
		}
	}
	for index := range data.Documents {
		if err := omitDocumentBody(ctx, &data.Documents[index], chunks); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// omitProjectBody leaves one project's description out as
// PagedIssueBootstrapBodies does. A project already without one is unchanged,
// so omitting twice gives what omitting once gives.
func omitProjectBody(ctx context.Context, project *domain.Project, chunks ResourceBodyChunks) error {
	if project.Description == "" && len(project.DescriptionRevisions) == 0 {
		return nil
	}
	if project.Summary == "" && project.Description != "" {
		preview, err := resourceBodyPreview(ctx, project.Description, chunks)
		if err != nil {
			return err
		}
		project.DescriptionPreview = preview
	}
	project.Description, project.DescriptionRevisions, project.DescriptionOmitted = "", nil, true
	return nil
}

// omitDocumentBody is omitProjectBody for one document's body.
func omitDocumentBody(ctx context.Context, doc *domain.Document, chunks ResourceBodyChunks) error {
	if doc.Content == "" && doc.ContentState == "" && len(doc.ContentData) == 0 && len(doc.Revisions) == 0 {
		return nil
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
	return nil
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
	// A body of exactly limit bytes counts as cut: that only ends the preview
	// before a final link that was in fact whole.
	cut := err != nil
	count := 0
	for index := range string(prefix) {
		if count == ResourceBodyPreviewRunes {
			prefix, cut = prefix[:index], true
			break
		}
		count++
	}
	// A cut inside the last rune leaves an incomplete sequence.
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		prefix, cut = prefix[:len(prefix)-1], true
	}
	if cut {
		prefix = trimCutPreviewLink(prefix)
	}
	return string(prefix), nil
}

var (
	// previewCutURL is a URL or path running to the end of a cut preview, in
	// URL characters only: text in other scripts after a slash is not a link.
	previewCutURL = regexp.MustCompile(`(?:[A-Za-z][A-Za-z0-9+.\-]*:)?/[A-Za-z0-9\-._~:/?#@!$&*+,;=%]*$`)
	// previewCutOpener is what introduced that URL: a Markdown image or link
	// target, an HTML tag or an autolink bracket.
	previewCutOpener = regexp.MustCompile(`(?:!?\[[^\]\n]*\]\(|<(?:[A-Za-z][^<>\n]*)?)$`)
)

// trimCutPreviewLink ends a cut preview before a link the cut landed in. File
// URL signing signs only the upload names the reader may open, and a cut name
// ("/uploads/diagr" of "/uploads/diagram.png") is no file, so the partial
// link would reach the client unsigned. Whole links before the cut stay and
// are signed like the body's.
func trimCutPreviewLink(prefix []byte) []byte {
	match := previewCutURL.FindIndex(prefix)
	if match == nil {
		return prefix
	}
	prefix = prefix[:match[0]]
	if opener := previewCutOpener.FindIndex(prefix); opener != nil {
		prefix = prefix[:opener[0]]
	}
	return prefix
}
