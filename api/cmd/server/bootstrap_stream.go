package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const (
	compatibilityBootstrapRoute = "GET /api/bootstrap"
	exportDownloadRoute         = "GET /api/exports/{id}/download"
	// Leave time in the web client's 30 s window to send a refusal or finish a write.
	compatibilityBootstrapBudget = 24 * time.Second
	legacyDownloadWriteMargin    = 3 * time.Second
)

type legacyDownloadAdmissionKey struct{}

var errLegacyDownloadDeadline = errors.New("legacy download reached its deadline")

// A full snapshot owns metadata and may stream directly if spool space runs
// out. Keep one active request per route through cleanup, with no waiters.
func admitLegacyDownloads(mux *http.ServeMux, next http.Handler, bootstrapBudget time.Duration) http.Handler {
	bootstraps, exports := make(chan struct{}, 1), make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			(r.URL.Path != "/api/bootstrap" && !strings.HasPrefix(r.URL.Path, "/api/exports/")) {
			next.ServeHTTP(w, r)
			return
		}
		_, route := mux.Handler(r)
		var gate chan struct{}
		var budget time.Duration
		switch route {
		case compatibilityBootstrapRoute:
			gate, budget = bootstraps, bootstrapBudget
		case exportDownloadRoute:
			gate, budget = exports, 5*time.Minute
		default:
			next.ServeHTTP(w, r)
			return
		}

		parent := r.Context()
		if parent.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		arrived := requestArrival(r)
		writer := &legacyDownloadWriter{ResponseWriter: w, ctx: parent, arrived: arrived}
		attempt := time.Now()
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		default:
			telemetry.Record(parent, telemetry.DownloadAdmission, attempt, time.Since(attempt))
			writeLegacyDownloadBusy(writer, r, route, false)
			writer.finishBody()
			return
		}
		telemetry.Record(parent, telemetry.DownloadAdmission, attempt, time.Since(attempt))
		deadline := arrived.Add(budget)
		ctx, cancel := context.WithDeadlineCause(parent, deadline, errLegacyDownloadDeadline)
		defer cancel()
		writer.ctx = ctx
		// net/http resets the deadline after it finishes the response.
		_ = http.NewResponseController(w).SetWriteDeadline(deadline.Add(legacyDownloadWriteMargin))
		defer func() {
			aborted := recover()
			if aborted != nil && aborted != http.ErrAbortHandler {
				panic(aborted)
			}
			if writer.firstByte.IsZero() && parent.Err() == nil && context.Cause(ctx) == errLegacyDownloadDeadline {
				writer.ctx = parent
				writeLegacyDownloadBusy(writer, r, route, true)
			} else if aborted != nil || ctx.Err() != nil || writer.writeErr != nil {
				// Once the status went out, abort the transport on a failed write
				// or deadline so a partial snapshot cannot look complete.
				panic(http.ErrAbortHandler)
			}
			writer.finishBody()
		}()
		if ctx.Err() == nil {
			next.ServeHTTP(writer, r.WithContext(context.WithValue(ctx, legacyDownloadAdmissionKey{}, route)))
		}
	})
}

func writeLegacyDownloadBusy(w http.ResponseWriter, r *http.Request, route string, expired bool) {
	message, code := "Workspace bootstrap is busy. Try again shortly.", "BOOTSTRAP_BUSY"
	if route == exportDownloadRoute {
		message, code = "Workspace export download is busy. Try again shortly.", "EXPORT_DOWNLOAD_BUSY"
	}
	if expired {
		if route == compatibilityBootstrapRoute {
			message, code = "Workspace bootstrap reached its deadline. Try again shortly.", "BOOTSTRAP_DEADLINE"
		} else {
			message, code = "Workspace export download reached its deadline. Try again shortly.", "EXPORT_DOWNLOAD_DEADLINE"
		}
	}
	header := w.Header()
	header.Del("Content-Length")
	header.Del("Content-Encoding")
	header.Del("Content-Disposition")
	header.Del(changeCursorHeader)
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Retry-After", "3")
	writeJSON(w, http.StatusServiceUnavailable, apiErrorBody{Error: message, Code: code, Type: apiErrorUnavailable, RequestID: requestIDFrom(r.Context())})
}

type legacyDownloadWriter struct {
	http.ResponseWriter
	ctx                context.Context
	arrived, firstByte time.Time
	writeErr           error
}

func (w *legacyDownloadWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *legacyDownloadWriter) WriteHeader(status int) {
	if w.ctx.Err() != nil {
		return
	}
	if status >= 200 && w.firstByte.IsZero() {
		w.firstByte = time.Now()
		telemetry.Record(w.ctx, telemetry.FirstByte, w.arrived, w.firstByte.Sub(w.arrived))
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *legacyDownloadWriter) Write(p []byte) (int, error) {
	if w.firstByte.IsZero() {
		w.WriteHeader(http.StatusOK)
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.ResponseWriter.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

func (w *legacyDownloadWriter) FlushError() error {
	if w.firstByte.IsZero() {
		w.WriteHeader(http.StatusOK)
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.writeErr = err
	}
	return err
}

func (w *legacyDownloadWriter) finishBody() {
	if !w.firstByte.IsZero() && w.writeErr == nil {
		telemetry.Record(w.ctx, telemetry.ResponseBody, w.firstByte, time.Since(w.firstByte))
	}
}

func detachLegacyDownload(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if store.RecordHydrationEnabled(r.Context()) {
			serveDetachedLegacyJSON(w, r, next)
		} else {
			next.ServeHTTP(w, r)
		}
	})
}

// The compatibility client still needs the full snapshot. Encode its large
// collections one entity at a time instead of creating another snapshot-sized
// JSON buffer alongside the decoded workspace.
func writeBootstrapJSON(w http.ResponseWriter, data domain.Bootstrap) {
	writeBootstrapWithFields(context.Background(), w, data, nil)
}

func writeBootstrapWithFields(ctx context.Context, w http.ResponseWriter, data domain.Bootstrap, stream func(string, *bufio.Writer, *json.Encoder) (bool, error), overrides ...map[string]json.RawMessage) {
	if store.RecordHydrationEnabled(ctx) {
		writeHydratedBootstrapWithFields(ctx, w, data, stream, overrides...)
		return
	}
	metadata := data
	metadata.Issues, metadata.Comments, metadata.Activities = nil, nil, nil
	metadata.Notifications, metadata.NotificationDeliveries = nil, nil
	raw, err := json.Marshal(metadata)
	if err != nil {
		writeError(w, 500, "Could not encode workspace")
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		writeError(w, 500, "Could not encode workspace")
		return
	}
	if len(overrides) > 0 {
		fields = overrides[0]
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	buffer := bufio.NewWriterSize(w, 64<<10)
	encoder := json.NewEncoder(buffer)
	buffer.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buffer.WriteByte(',')
		}
		if err := encoder.Encode(key); err != nil {
			return
		}
		buffer.WriteByte(':')
		if stream != nil {
			handled, err := stream(key, buffer, encoder)
			if err != nil {
				log.Printf("bootstrap stream field=%s: could not encode snapshot", key)
				return
			}
			if handled {
				continue
			}
		}
		switch key {
		case "issues":
			err = encodeBootstrapArray(buffer, encoder, data.Issues)
		case "comments":
			err = encodeBootstrapMap(buffer, encoder, data.Comments)
		case "activities":
			err = encodeBootstrapMap(buffer, encoder, data.Activities)
		case "notifications":
			err = encodeBootstrapArray(buffer, encoder, data.Notifications)
		case "notificationDeliveries":
			err = encodeBootstrapArray(buffer, encoder, data.NotificationDeliveries)
		default:
			_, err = buffer.Write(fields[key])
		}
		if err != nil {
			log.Printf("bootstrap stream field=%s: could not encode snapshot", key)
			return
		}
	}
	buffer.WriteString("}\n")
	_ = buffer.Flush()
}

type bootstrapCredentialVisibilityKey struct{}
type bootstrapCredentialVisibility map[string]map[string]bool

func captureBootstrapCredentialVisibility(r *http.Request, data domain.Bootstrap) *http.Request {
	key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if !ok || !apiKeyTeamRestrictionSelected(key) {
		return r
	}
	visible := bootstrapCredentialVisibility{}
	add := func(kind, id string) {
		if visible[kind] == nil {
			visible[kind] = map[string]bool{}
		}
		visible[kind][id] = true
	}
	for _, item := range data.Issues {
		add("issue", item.ID)
	}
	for _, item := range data.Projects {
		add("project", item.ID)
	}
	for _, item := range data.Documents {
		add("document", item.ID)
	}
	for _, item := range data.Initiatives {
		add("initiative", item.ID)
	}
	for _, item := range data.Cycles {
		add("cycle", item.ID)
	}
	for _, item := range data.Teams {
		add("team", item.ID)
	}
	for _, item := range data.Reviews {
		add("review", item.ID)
		add("review", item.SlugID)
	}
	return r.WithContext(context.WithValue(r.Context(), bootstrapCredentialVisibilityKey{}, visible))
}

type bootstrapStreamScope struct {
	projectList  bool
	issueDetails map[string]bool
}

func (s *server) writeStoredBootstrap(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, scope bootstrapStreamScope, overrides ...map[string]json.RawMessage) {
	const maxScopedIDs = 500
	projectList, detailScope := scope.projectList, scope.issueDetails
	visible := map[string]bool{}
	visibleIssues := map[string]bool{}
	for _, issue := range data.Issues {
		if detailScope == nil || detailScope[issue.ID] {
			visible[issue.ID] = true
		}
		visibleIssues[issue.ID] = true
	}
	for _, document := range data.Documents {
		visible[document.ID] = true
	}
	for _, project := range data.Projects {
		visible[project.ID] = true
		for _, milestone := range project.Milestones {
			visible[milestone.ID] = true
		}
	}
	var contentIDs []string
	if projectList || detailScope != nil {
		contentIDs = make([]string, 0, len(visible))
		for id := range visible {
			contentIDs = append(contentIDs, id)
		}
		slices.Sort(contentIDs)
	}
	users := map[string]domain.User{}
	for _, user := range data.Users {
		users[user.ID] = user
	}
	key, credential := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	scoped := credential && apiKeyTeamRestrictionSelected(key)
	captured, hasCaptured := r.Context().Value(bootstrapCredentialVisibilityKey{}).(bootstrapCredentialVisibility)
	resourceVisible := func(kind, id string) bool {
		if hasCaptured {
			return captured[kind][id]
		}
		if kind == "issue" {
			return visibleIssues[id]
		}
		return credentialResourceExists(&data, kind, id)
	}
	visibleNotification := func(item domain.Notification) bool {
		if item.IssueID != "" {
			return resourceVisible("issue", item.IssueID)
		}
		if item.ProjectID != "" {
			return resourceVisible("project", item.ProjectID)
		}
		if item.ReviewID != "" {
			return resourceVisible("review", item.ReviewID)
		}
		switch item.SourceType {
		case "issue", "project", "initiative", "document", "cycle", "team":
			return resourceVisible(item.SourceType, item.SourceID)
		}
		return true
	}
	visibleNotifications := map[string]bool{}
	if scoped {
		if err := s.store.WalkContentRecords(r.Context(), data.Workspace.URLKey, "notification", func(_ string, raw json.RawMessage) error {
			var item domain.Notification
			if err := json.Unmarshal(raw, &item); err != nil {
				return err
			}
			if item.RecipientID == data.Viewer.ID && item.DeletedAt == nil && item.ArchivedAt == nil && visibleNotification(item) {
				visibleNotifications[item.ID] = true
			}
			return nil
		}); err != nil {
			issueRecordsError(w, err)
			return
		}
	}
	lean := leanBootstrapRequested(r)
	writeBootstrapWithFields(r.Context(), w, data, func(field string, buffer *bufio.Writer, encoder *json.Encoder) (bool, error) {
		if lean {
			switch field {
			case "issues":
				// The outline already is the list projection: no per-issue read.
				buffer.WriteByte('[')
				for i, issue := range data.Issues {
					if i > 0 {
						buffer.WriteByte(',')
					}
					if err := encodeBootstrapValue(r.Context(), buffer, encoder, leanIssueRecord(issue)); err != nil {
						return true, err
					}
				}
				buffer.WriteByte(']')
				return true, nil
			case "comments", "activities":
				buffer.WriteString("{}")
				return true, nil
			}
		}
		if field == "issues" {
			if len(data.Issues) == 0 {
				buffer.WriteString("[]")
				return true, nil
			}
			buffer.WriteByte('[')
			count := 0
			encode := func(issue domain.Issue) error {
				if count > 0 {
					buffer.WriteByte(',')
				}
				count++
				return encodeBootstrapValue(r.Context(), buffer, encoder, issue)
			}
			outlines := map[string]int{}
			query := store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Archived: "all"}
			if detailScope != nil || projectList {
				query.RestrictToIssueIDs = true
			}
			for index, issue := range data.Issues {
				outlines[issue.ID] = index
				if query.RestrictToIssueIDs && (detailScope == nil || detailScope[issue.ID]) {
					query.IssueIDs = append(query.IssueIDs, issue.ID)
				}
			}
			nextOutline := 0
			encodeOutlines := func(end int) error {
				for ; nextOutline < end; nextOutline++ {
					if err := encode(data.Issues[nextOutline]); err != nil {
						return err
					}
				}
				return nil
			}
			writeBody := func(issue domain.Issue) error {
				index, ok := outlines[issue.ID]
				if !ok {
					return nil
				}
				if detailScope != nil {
					// The body queries and outlines have the same collection order.
					if err := encodeOutlines(index); err != nil {
						return err
					}
					nextOutline = index + 1
				}
				outline := data.Issues[index]
				issue.Team = outline.Team
				issue.State = outline.State
				issue.Creator = outline.Creator
				issue.Assignee = outline.Assignee
				issue.Delegate = outline.Delegate
				issue.Project = outline.Project
				issue.ParentID = outline.ParentID
				issue.SubIssueIDs = outline.SubIssueIDs
				issue.Relations = outline.Relations
				issue.Labels = outline.Labels
				if scoped {
					issue.CycleID = outline.CycleID
					issue.ProjectMilestoneID = outline.ProjectMilestoneID
					issue.SuggestedLabelIDs = outline.SuggestedLabelIDs
					issue.SuggestedProjectIDs = outline.SuggestedProjectIDs
					issue.SuggestedTeamIDs = outline.SuggestedTeamIDs
					issue.SuggestedDuplicateIDs = outline.SuggestedDuplicateIDs
					issue.SuggestedRelatedIDs = outline.SuggestedRelatedIDs
				}
				// The outline carries the decorated agent task state (issue records store it empty).
				issue.AgentSessionState = outline.AgentSessionState
				issue.IsSummary = false
				return encode(issue)
			}
			if query.RestrictToIssueIDs {
				for batch := range slices.Chunk(query.IssueIDs, maxScopedIDs) {
					batchQuery := query
					batchQuery.IssueIDs = batch
					if err := s.store.WalkBootstrapIssueBodies(r.Context(), batchQuery, writeBody); err != nil {
						return true, err
					}
				}
			} else if err := s.store.WalkBootstrapIssueBodies(r.Context(), query, writeBody); err != nil {
				return true, err
			}
			if detailScope != nil {
				if err := encodeOutlines(len(data.Issues)); err != nil {
					return true, err
				}
			}
			buffer.WriteByte(']')
			return true, nil
		}
		kind := ""
		object := false
		switch field {
		case "comments":
			kind = "comment"
			object = true
		case "activities":
			kind = "activity"
			object = true
		case "notifications":
			kind = "notification"
		case "notificationDeliveries":
			kind = "delivery"
		default:
			return false, nil
		}
		if object {
			buffer.WriteByte('{')
		} else {
			buffer.WriteByte('[')
		}
		resourceKey := ""
		haveResource := false
		count := 0
		var resources []string
		if object {
			resources = contentIDs
		}
		err := s.store.WalkContentRecordsForResources(r.Context(), data.Workspace.URLKey, kind, resources, func(resource string, raw json.RawMessage) error {
			var value any
			switch kind {
			case "comment":
				if !visible[resource] {
					return nil
				}
				var item domain.Comment
				if err := json.Unmarshal(raw, &item); err != nil {
					return err
				}
				if user, ok := users[item.User.ID]; ok {
					item.User = user
				}
				value = item
			case "activity":
				if !visible[resource] {
					return nil
				}
				var item domain.ActivityEvent
				if err := json.Unmarshal(raw, &item); err != nil {
					return err
				}
				if user, ok := users[item.Actor.ID]; ok {
					item.Actor = user
				}
				value = item
			case "notification":
				var item domain.Notification
				if err := json.Unmarshal(raw, &item); err != nil {
					return err
				}
				// The inbox only shows live rows; deleted and archived ones are
				// history. Sending them here let a cached snapshot keep them.
				if item.DeletedAt != nil || item.ArchivedAt != nil {
					return nil
				}
				if !s.authDisabled && item.RecipientID != data.Viewer.ID {
					return nil
				}
				if scoped && !visibleNotifications[item.ID] {
					return nil
				}
				if user, ok := users[item.Actor.ID]; ok {
					item.Actor = user
				}
				value = item
			case "delivery":
				var item domain.NotificationDelivery
				if err := json.Unmarshal(raw, &item); err != nil {
					return err
				}
				if !s.authDisabled && item.RecipientID != data.Viewer.ID {
					return nil
				}
				if scoped && !visibleNotifications[item.NotificationID] {
					return nil
				}
				value = item
			}
			if object && (!haveResource || resource != resourceKey) {
				if haveResource {
					buffer.WriteString("],")
				}
				if err := encoder.Encode(resource); err != nil {
					return err
				}
				buffer.WriteString(":[")
				resourceKey = resource
				haveResource = true
				count = 0
			}
			if count > 0 {
				buffer.WriteByte(',')
			}
			count++
			return encodeBootstrapValue(r.Context(), buffer, encoder, value)
		})
		if err != nil {
			return true, err
		}
		if object {
			if haveResource {
				buffer.WriteByte(']')
			}
			buffer.WriteByte('}')
		} else {
			buffer.WriteByte(']')
		}
		return true, nil
	}, overrides...)
}

// Planning pages need the workspace issue directory for relationships and
// counts, but only open the selected project's issue bodies and favorites.
// Select them from the projection after all visibility filters have run.
func planningIssueDetails(r *http.Request, data domain.Bootstrap) map[string]bool {
	projection := r.Header.Get("X-Flow-Projection")
	var projectID string
	if encoded, ok := strings.CutPrefix(projection, "project-detail:"); ok {
		ref, err := url.PathUnescape(encoded)
		if err != nil || ref == "" {
			return nil
		}
		if index := domain.IndexBySlugRef(data.Projects, ref, domain.ProjectSlugKey); index >= 0 {
			projectID = data.Projects[index].ID
		}
	} else if projection != "initiative-detail" {
		return nil
	}
	details := make(map[string]bool)
	for _, favorite := range data.Favorites {
		if favorite.ResourceType == "issue" && favorite.UserID == data.Viewer.ID {
			details[favorite.ResourceID] = true
		}
	}
	if projectID != "" {
		for _, issue := range data.Issues {
			if issue.Project != nil && issue.Project.ID == projectID {
				details[issue.ID] = true
			}
		}
	}
	return details
}

func encodeBootstrapArray[T any](w io.Writer, encoder *json.Encoder, items []T, contexts ...context.Context) error {
	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	if items == nil {
		_, err := io.WriteString(w, "null")
		return err
	}
	if _, err := io.WriteString(w, "["); err != nil {
		return err
	}
	for i := range items {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		var err error
		if buffer, ok := w.(*bufio.Writer); ok {
			err = encodeBootstrapValue(ctx, buffer, encoder, &items[i])
		} else {
			err = encoder.Encode(&items[i])
		}
		if err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "]")
	return err
}

func encodeBootstrapValue(ctx context.Context, buffer *bufio.Writer, encoder *json.Encoder, value any) error {
	if !store.RecordHydrationEnabled(ctx) {
		return encoder.Encode(value)
	}
	if err := encodeHydratedJSON(ctx, buffer, reflect.ValueOf(value), 0); err != nil {
		return err
	}
	return buffer.WriteByte('\n')
}

// Preserve the legacy field ordering and newlines while visiting each field
// directly. Marshaling metadata first duplicates every project and document.
func writeHydratedBootstrapWithFields(ctx context.Context, w http.ResponseWriter, data domain.Bootstrap, stream func(string, *bufio.Writer, *json.Encoder) (bool, error), overrides ...map[string]json.RawMessage) {
	ctx = hydratedSigningContext(ctx, w)
	value := reflect.ValueOf(data)
	fields := map[string]streamField{}
	keys := []string{}
	for _, field := range streamPlanFor(value.Type()) {
		item := value.Field(field.index)
		if field.omitEmpty && isEmptyJSONValue(item) {
			continue
		}
		var name string
		_ = json.Unmarshal(field.key[:len(field.key)-1], &name)
		keys = append(keys, name)
		fields[name] = field
	}
	if len(overrides) > 0 {
		keys = keys[:0]
		for name := range overrides[0] {
			keys = append(keys, name)
		}
	}
	slices.Sort(keys)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	prepareHydratedBootstrapSpool(w, data)
	buffer := bufio.NewWriterSize(w, 64<<10)
	encoder := json.NewEncoder(buffer)
	buffer.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buffer.WriteByte(',')
		}
		if err := encoder.Encode(key); err != nil {
			panic(http.ErrAbortHandler)
		}
		buffer.WriteByte(':')
		if stream != nil {
			handled, err := stream(key, buffer, encoder)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			if handled {
				continue
			}
		}
		var err error
		switch key {
		case "issues":
			err = encodeBootstrapArray(buffer, encoder, data.Issues, ctx)
		case "comments":
			err = encodeBootstrapMap(buffer, encoder, data.Comments, ctx)
		case "activities":
			err = encodeBootstrapMap(buffer, encoder, data.Activities, ctx)
		case "notifications":
			err = encodeBootstrapArray(buffer, encoder, data.Notifications, ctx)
		case "notificationDeliveries":
			err = encodeBootstrapArray(buffer, encoder, data.NotificationDeliveries, ctx)
		default:
			if len(overrides) > 0 {
				err = writeHydratedEncodedJSON(ctx, buffer, overrides[0][key])
			} else {
				err = encodeHydratedJSON(ctx, buffer, value.Field(fields[key].index), 0)
			}
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	buffer.WriteString("}\n")
	if err := buffer.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func encodeBootstrapMap[T any](w io.Writer, encoder *json.Encoder, items map[string][]T, contexts ...context.Context) error {
	if items == nil {
		_, err := io.WriteString(w, "null")
		return err
	}
	if _, err := io.WriteString(w, "{"); err != nil {
		return err
	}
	i := 0
	for key, values := range items {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		if err := encoder.Encode(key); err != nil {
			return err
		}
		if _, err := io.WriteString(w, ":"); err != nil {
			return err
		}
		if err := encodeBootstrapArray(w, encoder, values, contexts...); err != nil {
			return err
		}
		i++
	}
	_, err := io.WriteString(w, "}")
	return err
}
