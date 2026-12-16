//go:build loadtest

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// SyntheticMetadata sizes a load-test workspace. Built only with -tags loadtest.
type SyntheticMetadata struct {
	Projects, Trash, Documents, Conversations int
	// Approximate serialized bytes per item.
	ProjectBytes, TrashBytes, DocumentBytes, ConversationBytes int
	TeamIDs                                                    []string
	// Zero retains the original fixture. Count and body growth are independent.
	CountScale, BodyScale float64
	Notifications         int
	UserIDs               []string
	Relations             bool
}

func filler(seed string, n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	for b.Len() < n {
		fmt.Fprintf(&b, "%s lorem ipsum dolor sit amet %d. ", seed, b.Len())
	}
	return b.String()[:n]
}

// syntheticSeedClock and syntheticSeedBatchBytes are the seed's clock and
// per-transaction write budget. The seed fixture pins both.
var (
	syntheticSeedClock      = time.Now
	syntheticSeedBatchBytes = 6 << 20
)

// SeedSyntheticMetadata appends synthetic projects, trash entries, documents
// and AI conversations in batches under the per-transaction write budget.
func (s *SQLiteStore) SeedSyntheticMetadata(ctx context.Context, workspace string, spec SyntheticMetadata) error {
	if !s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	var err error
	spec, err = scaleSyntheticSpec(spec)
	if err != nil {
		return err
	}
	batchBytes := syntheticSeedBatchBytes
	kinds := []struct {
		field       string
		total, size int
		add         func(data *domain.Bootstrap, index int, now time.Time)
	}{
		{"projects", spec.Projects, spec.ProjectBytes, func(data *domain.Bootstrap, i int, now time.Time) {
			data.Projects = append(data.Projects, scaleSyntheticProject(data.Viewer, spec, i, now))
		}},
		{"trash", spec.Trash, spec.TrashBytes, func(data *domain.Bootstrap, i int, now time.Time) {
			data.Trash = append(data.Trash, syntheticTrash(data.Viewer, spec, i, now))
		}},
		{"documents", spec.Documents, spec.DocumentBytes, func(data *domain.Bootstrap, i int, now time.Time) {
			data.Documents = append(data.Documents, scaleSyntheticDocument(data.Viewer, spec, i, now))
		}},
		{"aiConversations", spec.Conversations, spec.ConversationBytes, func(data *domain.Bootstrap, i int, now time.Time) {
			data.AIConversations = append(data.AIConversations, syntheticConversation(data.Viewer, i, spec.ConversationBytes, now))
		}},
		{"notifications", spec.Notifications, 1000, func(data *domain.Bootstrap, i int, now time.Time) {
			userID := data.Viewer.ID
			if len(spec.UserIDs) > 0 {
				userID = spec.UserIDs[i%len(spec.UserIDs)]
			}
			projectID := ""
			if spec.Projects > 0 {
				projectID = SyntheticProjectID(i % spec.Projects)
			}
			data.Notifications = append(data.Notifications, domain.Notification{ID: SyntheticNotificationID(i), RecipientID: userID, Type: "project.updated", SourceType: "project", SourceID: projectID, ProjectID: projectID, Actor: data.Viewer, Category: "updates", OccurrenceCount: 1, CreatedAt: now, UpdatedAt: now})
		}},
	}
	seeded := false
	for _, kind := range kinds {
		perBatch := max(1, batchBytes/max(1, kind.size))
		for start := 0; start < kind.total; start += perBatch {
			first, end, add := start, min(kind.total, start+perBatch), kind.add
			mutate := func(data *domain.Bootstrap) (string, error) {
				now := syntheticSeedClock().UTC()
				for i := first; i < end; i++ {
					add(data, i, now)
				}
				return "loadtest.seeded", nil
			}
			if err := s.seedSyntheticBatchBounded(ctx, workspace, kind.field, mutate); err != nil {
				return fmt.Errorf("seed batch %d-%d: %w", first, end, err)
			}
			seeded = true
		}
	}
	if seeded {
		// The batches wrote canonical rows only: install them once, through
		// the bounded SQL recovery every peer change uses.
		return s.ReloadWorkspace(ctx, workspace)
	}
	return nil
}

// SyntheticProjectID is the ID of the i-th seeded project. Seeded records
// use the ID prefixes the API gives real records (idgen "project_",
// "comment_", ...), because lookups by ID take their fast path from that
// prefix: an unprefixed fixture ID measures a whole-workspace search that
// real data never takes.
func SyntheticProjectID(i int) string {
	return fmt.Sprintf("project_load_%05d", i)
}

func syntheticProject(creator domain.User, spec SyntheticMetadata, i int, now time.Time) domain.Project {
	id := SyntheticProjectID(i)
	history := make([]domain.ProjectProgressHistoryPoint, 0, 30)
	for d := 0; d < 30; d++ {
		history = append(history, domain.ProjectProgressHistoryPoint{Date: now.AddDate(0, 0, -d), Value: float64(d)})
	}
	comments := make([]domain.Comment, 0, 4)
	for c := 0; c < 4; c++ {
		comments = append(comments, domain.Comment{ID: fmt.Sprintf("comment_load_project_%05d_%d", i, c), Body: filler("comment", spec.ProjectBytes/16), User: creator, CreatedAt: now, Reactions: map[string][]string{}})
	}
	return domain.Project{
		ID: id, Name: fmt.Sprintf("Load project %d", i), SlugID: fmt.Sprintf("load-project-%d-%012x", i, i),
		Summary: filler("summary", 120), Description: filler("description", spec.ProjectBytes/3),
		Color: "#5E6AD2", Health: "onTrack", TeamIDs: []string{spec.TeamIDs[i%len(spec.TeamIDs)]}, MemberIDs: []string{creator.ID},
		LabelIDs: []string{}, DependencyIDs: []string{}, Initiatives: []string{}, Customers: []string{},
		Resources: []domain.ProjectResource{}, Milestones: []domain.ProjectMilestone{},
		Comments:             comments,
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: fmt.Sprintf("project_description_revision_load_%05d", i), ProjectID: id, Description: filler("revision", spec.ProjectBytes/6), Author: creator, CreatedAt: now}},
		IssueCountHistory:    history, ScopeHistory: history, ProgressHistory: history,
		CreatedAt: now, UpdatedAt: now,
	}
}

func syntheticTrash(creator domain.User, spec SyntheticMetadata, i int, now time.Time) domain.TrashEntry {
	payload, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("lt-trash-res-%d", i), "content": filler("trash", spec.TrashBytes)})
	return domain.TrashEntry{ID: fmt.Sprintf("lt-trash-%04d", i), ResourceType: "document", ResourceID: fmt.Sprintf("lt-trash-res-%d", i), Title: fmt.Sprintf("Deleted %d", i), Payload: payload, TeamIDs: []string{spec.TeamIDs[i%len(spec.TeamIDs)]}, DeletedBy: creator, DeletedAt: now, ExpiresAt: now.AddDate(0, 1, 0)}
}

// SyntheticDocumentID is the ID of the i-th seeded document. Like real
// documents ("document_" from idgen) it names its collection: an ID lookup
// takes the documents collection from that prefix, while an unprefixed
// fixture ID made each lookup search the whole workspace.
func SyntheticDocumentID(i int) string {
	return fmt.Sprintf("document_load_%04d", i)
}

// SyntheticDocumentRevisionID is the ID of the i-th seeded document's
// revision, in the "revision_" form the API gives document revisions.
func SyntheticDocumentRevisionID(i int) string {
	return fmt.Sprintf("revision_load_%05d", i)
}

// SyntheticNotificationID is the ID of the i-th seeded notification, in the
// "notification_" form the API gives notifications.
func SyntheticNotificationID(i int) string {
	return fmt.Sprintf("notification_load_%06d", i)
}

func syntheticDocument(creator domain.User, spec SyntheticMetadata, i int, now time.Time) domain.Document {
	return domain.Document{ID: SyntheticDocumentID(i), SlugID: fmt.Sprintf("lt-doc-%d-%012x", i, i), Title: fmt.Sprintf("Load document %d", i), Content: filler("document", spec.DocumentBytes), Creator: creator, TeamIDs: []string{spec.TeamIDs[i%len(spec.TeamIDs)]}, CreatedAt: now, UpdatedAt: now}
}

func syntheticConversation(creator domain.User, i, size int, now time.Time) domain.AIConversation {
	return domain.AIConversation{ID: fmt.Sprintf("lt-conv-%04d", i), UserID: creator.ID, Title: fmt.Sprintf("Conversation %d", i), Status: "done", Context: map[string]any{"transcript": filler("chat", size)}, CreatedAt: now, UpdatedAt: now}
}

// WorkspaceStateBytes reports the stored state row size and the serialized
// size of the large metadata collections, for load-test reporting.
func (s *SQLiteStore) WorkspaceStateBytes(ctx context.Context, workspace string) (map[string]int, error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	return s.workspaceStateBytesBounded(ctx, workspace)
}
