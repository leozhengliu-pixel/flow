package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"flow/api/internal/boundedcrdt"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

var collaborativeMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

func parseDocumentBody(markdown string) map[string]any {
	source := []byte(markdown)
	root := collaborativeMarkdown.Parser().Parse(text.NewReader(source))
	result := map[string]any{"type": "doc", "content": parseDocumentBlocks(root, source)}
	if len(documentChildren(result)) == 0 {
		result["content"] = []any{map[string]any{"type": "paragraph"}}
	}
	return result
}

func parseDocumentBlocks(parent ast.Node, source []byte) []any {
	var nodes []any
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		node := map[string]any{}
		switch child := child.(type) {
		case *ast.Paragraph, *ast.TextBlock:
			node["type"] = "paragraph"
		case *ast.Heading:
			node["type"], node["attrs"] = "heading", map[string]any{"level": child.Level}
		case *ast.Blockquote:
			node["type"] = "blockquote"
		case *ast.List:
			node["type"] = "bulletList"
			if child.IsOrdered() {
				node["type"], node["attrs"] = "orderedList", map[string]any{"start": child.Start}
			} else if item := child.FirstChild(); item != nil && taskCheckbox(item) != nil {
				node["type"] = "taskList"
			}
		case *ast.ListItem:
			node["type"] = "listItem"
			if checkbox := taskCheckbox(child); checkbox != nil {
				node["type"], node["attrs"] = "taskItem", map[string]any{"checked": checkbox.IsChecked}
			}
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			language := ""
			if fenced, ok := child.(*ast.FencedCodeBlock); ok {
				language = string(fenced.Language(source))
			}
			node["type"] = "codeBlock"
			if language != "" {
				node["attrs"] = map[string]any{"language": language}
			}
			var code strings.Builder
			for i := 0; i < child.Lines().Len(); i++ {
				segment := child.Lines().At(i)
				code.Write(segment.Value(source))
			}
			if code.Len() != 0 {
				node["content"] = []any{map[string]any{"type": "text", "text": strings.TrimSuffix(code.String(), "\n")}}
			}
		case *ast.ThematicBreak:
			node["type"] = "horizontalRule"
		case *extast.Table:
			node["type"] = "table"
		case *extast.TableRow, *extast.TableHeader:
			node["type"] = "tableRow"
		case *extast.TableCell:
			node["type"] = "tableCell"
			if _, header := child.Parent().(*extast.TableHeader); header {
				node["type"] = "tableHeader"
			}
			node["attrs"] = map[string]any{"colspan": 1, "rowspan": 1}
			node["content"] = []any{map[string]any{"type": "paragraph", "content": parseDocumentInline(child, source, nil)}}
		case *ast.HTMLBlock:
			var raw strings.Builder
			for i := 0; i < child.Lines().Len(); i++ {
				segment := child.Lines().At(i)
				raw.Write(segment.Value(source))
			}
			node["type"] = "paragraph"
			node["content"] = []any{map[string]any{"type": "text", "text": strings.TrimSuffix(raw.String(), "\n")}}
		default:
			continue
		}
		if _, done := node["content"]; !done && child.HasChildren() {
			var content []any
			if child.FirstChild().Type() == ast.TypeInline {
				content = parseDocumentInline(child, source, nil)
				if len(content) == 1 && documentNode(content[0])["type"] == "image" {
					nodes = append(nodes, content[0])
					continue
				}
			} else {
				content = parseDocumentBlocks(child, source)
			}
			if len(content) > 0 {
				node["content"] = content
			}
		}
		nodes = append(nodes, node)
	}
	return nodes
}

func taskCheckbox(item ast.Node) *extast.TaskCheckBox {
	if first := item.FirstChild(); first != nil {
		checkbox, _ := first.FirstChild().(*extast.TaskCheckBox)
		return checkbox
	}
	return nil
}

func parseDocumentInline(parent ast.Node, source []byte, marks []any) []any {
	var nodes []any
	addText := func(value string, marks []any) {
		if value == "" {
			return
		}
		node := map[string]any{"type": "text", "text": value}
		if len(marks) != 0 {
			node["marks"] = marks
		}
		nodes = append(nodes, node)
	}
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		var mark map[string]any
		switch child := child.(type) {
		case *ast.Text:
			addText(string(child.Value(source)), marks)
			if child.HardLineBreak() {
				nodes = append(nodes, map[string]any{"type": "hardBreak"})
			} else if child.SoftLineBreak() {
				addText(" ", marks)
			}
			continue
		case *ast.String:
			addText(string(child.Value), marks)
			continue
		case *ast.Emphasis:
			name := "italic"
			if child.Level == 2 {
				name = "bold"
			}
			mark = map[string]any{"type": name}
		case *extast.Strikethrough:
			mark = map[string]any{"type": "strike"}
		case *ast.CodeSpan:
			mark = map[string]any{"type": "code"}
		case *ast.Link:
			mark = map[string]any{"type": "link", "attrs": map[string]any{"href": string(child.Destination)}}
		case *ast.AutoLink:
			mark = map[string]any{"type": "link", "attrs": map[string]any{"href": string(child.URL(source))}}
			addText(string(child.Label(source)), append(append([]any(nil), marks...), mark))
			continue
		case *ast.Image:
			attrs := map[string]any{"src": string(child.Destination), "alt": string(child.Text(source))}
			if len(child.Title) != 0 {
				attrs["title"] = string(child.Title)
			}
			nodes = append(nodes, map[string]any{"type": "image", "attrs": attrs})
			continue
		}
		next := marks
		if mark != nil {
			next = append(append([]any(nil), marks...), mark)
		}
		nodes = append(nodes, parseDocumentInline(child, source, next)...)
	}
	return nodes
}

func documentBodyFields(input documentInput) bool {
	return input.Content != nil || input.ContentData != nil || input.ContentState != nil
}

type documentBodyHead struct {
	collaboration  string
	version        int64
	contentVersion int64
	role           string

	workspaceID, epoch string
}

// documentBodySnapshot reads the access to one document and checks that it still
// holds. The policy also moves for people who have nothing to do with the
// document, so read it again as often as BeginDocumentDetailRead does. There is
// no read when the documents are not stored as rows.
func (s *server) documentBodySnapshot(ctx context.Context, workspace, id, userID string) (*store.IssueReadSnapshot, domain.Bootstrap, error) {
	first := ""
	for attempt := 1; ; attempt++ {
		fields := store.WriteCollections{Documents: true}
		read, err := s.store.BeginIssueReadSnapshot(ctx, workspace, &fields)
		if err != nil {
			return nil, domain.Bootstrap{}, err
		}
		workspaceID, _ := read.Authority()
		if attempt == 1 {
			first = workspaceID
		} else if workspaceID != first {
			read.Close()
			return nil, domain.Bootstrap{}, store.ErrAuthForbidden
		}
		if fields.NeedsInstalledWrite() {
			read.Close()
			return nil, domain.Bootstrap{}, nil
		}
		data, err := read.DocumentSaveAccess(workspace, userID, id, nil)
		if err == nil {
			_, err = read.End()
		}
		if err == nil {
			err = read.Validate()
		}
		if err == nil {
			return read, data, nil
		}
		read.Close()
		if !errors.Is(err, store.ErrResourceAccessChanged) || errors.Is(err, store.ErrAuthForbidden) || attempt == 3 {
			return nil, domain.Bootstrap{}, err
		}
	}
}

// Return only the body fence. Keep the permission projection and any
// retained document strings inside their read lifetime.
func (s *server) documentBodyHead(ctx context.Context, workspace, id, userID string, key *domain.APIKey) (documentBodyHead, error) {
	var data domain.Bootstrap
	var epoch string
	snapshot := s.store.DocumentPointSaveEnabled() && key == nil
	if snapshot {
		read, access, err := s.documentBodySnapshot(ctx, workspace, id, userID)
		if err != nil {
			return documentBodyHead{}, err
		}
		if read == nil {
			if err := s.ensureCurrentWorkspace(ctx, workspace); err != nil {
				if !store.InteractiveWrite(ctx) {
					return documentBodyHead{}, err
				}
				if isNoRows(err) {
					return documentBodyHead{}, errNotFound
				}
				return documentBodyHead{}, store.PreWriteDatabaseError(err)
			}
			snapshot = false
		} else {
			defer read.Close()
			data = access
			_, epoch = read.Authority()
		}
	}
	if !snapshot {
		read, err := s.store.BeginDocumentDetailRead(ctx, workspace, userID, key, store.DocumentReadRequest{
			Ref: id, SkipProjects: true, AuthorizationOnly: true,
		})
		if err != nil {
			return documentBodyHead{}, err
		}
		defer read.Close()
		data = read.Data
		epoch = read.AuthzEpoch()
	}
	document, err := documentByID(&data, id)
	if err != nil || document.ID != id || snapshot && userID != "" && !store.DocumentVisible(data, *document) {
		return documentBodyHead{}, nil
	}
	return documentBodyHead{
		collaboration: strings.Clone(firstNonEmpty(document.CollaborationID, document.ID)),
		version:       document.Version, contentVersion: document.ContentVersion,
		workspaceID: strings.Clone(data.Workspace.ID), epoch: strings.Clone(epoch),
		role: strings.Clone(s.requestDocumentRole(ctx, data, *document)),
	}, nil
}

func (s *server) prepareDocumentBodyPatch(r *http.Request, generation store.DocumentBodyGeneration, input documentInput) (documentInput, func(), error) {
	ctx := r.Context()
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	}
	head, err := s.documentBodyHead(ctx, generation.Workspace, generation.RecordID, userID, documentRecordCredential(r))
	if err != nil {
		return input, nil, err
	}
	if !canEditDocument(head.role) {
		return input, nil, store.ErrAuthForbidden
	}
	version, contentVersion, current := head.version, head.contentVersion, head.collaboration
	if current != generation.CollaborationID || input.ExpectedContentVersion != nil && *input.ExpectedContentVersion != contentVersion {
		return input, nil, store.ErrDocumentBodyGeneration
	}
	base, err := s.store.BeginDocumentBodyBase(ctx, generation.Workspace, generation.RecordID, version, contentVersion)
	if err != nil {
		return input, nil, err
	}
	defer base.Close()
	input.ExpectedContentVersion = &contentVersion
	return s.mergeDocumentBodyPatch(ctx, base, generation.Seed, input)
}

func (s *server) mergeDocumentBodyPatch(ctx context.Context, base *store.DocumentCheckpointBase, seed []byte, input documentInput) (documentInput, func(), error) {
	admit := s.documentBodyAdmission(ctx)
	engine, err := boundedcrdt.NewDoc(ctx, admit)
	if err != nil {
		return input, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			engine.Close()
		}
	}()
	if err := applyDocumentBodyBase(engine, base, seed); err != nil {
		return input, nil, err
	}
	if base.State == "" && len(base.BinaryState) == 0 && len(seed) == 0 {
		return input, nil, store.ErrDocumentBodyGeneration
	}
	mergeState := input.ContentState != nil && *input.ContentState != ""
	if mergeState {
		if err := engine.ApplyState(*input.ContentState); err != nil {
			return input, nil, boundedMentionError(err)
		}
	} else {
		target := input.ContentData
		if target == nil && input.Content != nil {
			release, err := admit(uint64(len(*input.Content))*16 + 4096)
			if err != nil {
				return input, nil, err
			}
			defer release()
			target = parseDocumentBody(*input.Content)
		}
		if target != nil {
			if err := engine.ReconcileDocumentJSON(target); err != nil {
				return input, nil, boundedMentionError(err)
			}
		}
	}
	// Work against the installed base. Uncompacted edits retain their clocks
	// and actors in the recovery log and merge with this state in the next fold.
	state, err := engine.EncodeState()
	if err != nil {
		return input, nil, err
	}
	rich, err := engine.DocumentJSON()
	if err != nil {
		return input, nil, err
	}
	if pending, err := engine.HasPending(); err != nil || pending {
		if err == nil {
			err = fmt.Errorf("%w: missing collaboration dependencies", errConflict)
		}
		return input, nil, err
	}
	content := documentBodyMarkdown(rich)
	input.Content, input.ContentState, input.ContentData = &content, &state, rich
	if !mergeState {
		input.DocumentUpdateIDs = nil
	}
	ok = true
	return input, engine.Close, nil
}

func applyDocumentBodyBase(engine *boundedcrdt.Doc, base *store.DocumentCheckpointBase, seed []byte) error {
	if len(base.BinaryState) > 0 {
		return engine.ApplyUpdate(base.BinaryState)
	}
	if base.State != "" {
		return engine.ApplyState(base.State)
	}
	if len(seed) != 0 {
		return engine.ApplyUpdate(seed)
	}
	return nil
}

func (s *server) broadcastDocumentBodyPatch(workspace string, document domain.Document) {
	if s.realtime == nil {
		return
	}
	id := firstNonEmpty(document.CollaborationID, document.ID)
	if base64.StdEncoding.DecodedLen(len(document.ContentState))+len(id)+200 > maxCollaborationFrameSize {
		s.broadcastDocumentBodyRefresh(workspace, id, document.ID)
		return
	}
	update, err := base64.StdEncoding.DecodeString(document.ContentState)
	if err != nil {
		return
	}
	updateID := newCollaborationID()
	frame := encodeCollaborationFrame(collaborationUpdateFrame, id, updateID, update)
	s.realtime.broadcastDocument(workspace, id, 0, realtimeSocketMessage{binary: true, data: frame})
	s.publishCollaborationEvent(workspace, "document.update", collaborationEventPayload{DocumentID: id, UpdateID: updateID, Data: document.ContentState})
}

func (s *server) broadcastDocumentBodyRefresh(workspace, id, record string) {
	s.realtime.broadcastDocumentRefresh(workspace, id, record)
	s.publishCollaborationEvent(workspace, "document.refresh", collaborationEventPayload{DocumentID: id, RecordID: record})
}
