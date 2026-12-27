package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// A check records that a stored history matched the callback image at a
// particular metadata revision. It retains just the digest of its inputs.
type projectProgressChecks struct {
	stamp copyStamp
	clean map[string][sha256.Size]byte
}

func (s *metadataLogicalSource) rememberProjectProgressChecks(checks *projectProgressChecks) {
	if s != nil && checks != nil && s.Stamp() == checks.stamp && !s.behind.Load() {
		s.progressChecks.Store(checks)
	}
}

// Full writes already have the issue and activity inputs. Check each stored
// history once per unknown metadata revision, then reread only rows whose
// inputs changed. A project the write already plans to rebuild needs no check.
func (s *SQLiteStore) checkProjectProgress(ctx context.Context, workspace string, data domain.Bootstrap, rebuild []string, previous *projectProgressChecks) ([]string, *projectProgressChecks, error) {
	pending := make(map[string]*domain.Project, len(data.Projects))
	unique := true
	for i := range data.Projects {
		project := &data.Projects[i]
		if _, found := slices.BinarySearch(rebuild, project.ID); found {
			continue
		}
		if _, exists := pending[project.ID]; exists || project.ID == "" {
			unique = false
		}
		pending[project.ID] = project
	}
	if len(pending) == 0 {
		return nil, nil, nil
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return nil, nil, err
	}
	image := newProjectProgressCheckImage(data, time.Now().UTC())
	compact := s.db.projectProgressCompaction
	warm := previous != nil && previous.stamp == stamp
	if !unique || !warm {
		inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, workspace, "projects")
		if err != nil {
			return nil, nil, err
		}
		if inline || !unique {
			stale, err := checkInlineProjectProgress(ctx, tx, workspace, data, image.now, compact, inline)
			return stale, nil, err
		}
	}
	checks := &projectProgressChecks{stamp: stamp, clean: make(map[string][sha256.Size]byte, len(pending))}
	var keys []string
	if warm {
		for id, project := range pending {
			if digest, ok := previous.clean[id]; ok && digest == image.digest(*project) {
				checks.clean[id] = digest
				delete(pending, id)
			}
		}
		if len(pending) == 0 {
			return nil, checks, nil
		}
		keys = sortedKeys(pending)
	}
	var stale []string
	check := func(project domain.Project, matched bool) {
		if refreshProjectProgressForm(&project, image.issues[project.ID], image.states, image.activities, image.settings, image.now, compact) {
			stale = append(stale, project.ID)
		} else if matched {
			checks.clean[project.ID] = image.digest(project)
		}
	}
	canonical, err := visitProjectProgressRecords(ctx, tx, workspace, keys, func(key string, row domain.Project) bool {
		if key != row.ID {
			return false
		}
		if header, ok := pending[key]; ok {
			project := *header
			copyProjectProgressHistories(&project, row)
			check(project, true)
			delete(pending, key)
		}
		return true
	})
	if err != nil {
		return nil, nil, err
	}
	if !canonical {
		stale, err := checkInlineProjectProgress(ctx, tx, workspace, data, image.now, compact, false)
		return stale, nil, err
	}
	for _, project := range pending {
		check(*project, false)
	}
	return stale, checks, nil
}

// Legacy inline and noncanonical records match by occurrence, including
// duplicate IDs. Keep their original comparison and avoid key-based reuse.
func checkInlineProjectProgress(ctx context.Context, tx *sqlTx, workspace string, data domain.Bootstrap, now time.Time, compact, inline bool) ([]string, error) {
	rows, err := readFullProjectRecords(ctx, tx, workspace, inline)
	if err != nil {
		return nil, err
	}
	data.Projects = slices.Clone(data.Projects)
	for i, j := range matchInlineProjects(data.Projects, rows) {
		copyProjectProgressHistories(&data.Projects[i], rows[j])
	}
	return progressChangedProjects(data, now, compact), nil
}

// A full write can carry forward checks for unchanged project rows when
// the installed revision accounts for exactly its own commits.
func (checks *projectProgressChecks) afterWrite(before, after []domain.Project, rebuilt []string, write *metadataWrite) *projectProgressChecks {
	write.mu.Lock()
	exact, next := write.exact, write.next
	write.mu.Unlock()
	if checks == nil || !exact || checks.stamp != (copyStamp{write.base.workspaceID, write.base.revision}) || len(before) != len(after) {
		return nil
	}
	kept := &projectProgressChecks{stamp: copyStamp{checks.stamp.workspaceID, next}, clean: make(map[string][sha256.Size]byte, len(checks.clean))}
	for i, project := range after {
		if project.ID != before[i].ID {
			return nil
		}
		if digest, ok := checks.clean[project.ID]; ok {
			if _, rebuilt := slices.BinarySearch(rebuilt, project.ID); !rebuilt && reflect.DeepEqual(before[i], project) {
				kept.clean[project.ID] = digest
			}
		}
	}
	return kept
}

type projectProgressCheckImage struct {
	issues     map[string][]progressIssue
	states     map[string]domain.WorkflowState
	activities map[string][]domain.ActivityEvent
	settings   map[string]domain.TeamSettings
	now        time.Time
}

func newProjectProgressCheckImage(data domain.Bootstrap, now time.Time) projectProgressCheckImage {
	image := projectProgressCheckImage{
		issues: make(map[string][]progressIssue), states: progressStates(data),
		activities: data.Activities, settings: data.TeamSettings, now: now,
	}
	for _, issue := range data.Issues {
		if issue.Project != nil {
			id := issue.Project.ID
			image.issues[id] = append(image.issues[id], progressIssueOf(issue))
		}
	}
	return image
}

// Include the order of issue contributions and transitions, since these
// affect floating-point sums and the replay of same-day changes.
func (image projectProgressCheckImage) digest(project domain.Project) [sha256.Size]byte {
	issues := image.issues[project.ID]
	start := progressStartDate(&project, issues)
	if start.IsZero() {
		return [sha256.Size]byte{}
	}
	end := utcDay(image.now)
	if end.Before(start) {
		end = start
	}
	var header [30]byte
	raw := binary.AppendVarint(header[:0], start.Unix())
	raw = binary.AppendVarint(raw, end.Unix())
	appendString := func(value string) {
		raw = binary.AppendUvarint(raw, uint64(len(value)))
		raw = append(raw, value...)
	}
	for _, issue := range issues {
		raw = binary.AppendVarint(raw, utcDay(issue.created).Unix())
		appendString(issue.state.Type)
		unestimated := unestimatedPoints(image.settings, issue.teamID)
		raw = binary.AppendUvarint(raw, math.Float64bits(unestimated))
		raw = binary.AppendUvarint(raw, math.Float64bits(estimateValue(issue.estimate, unestimated)))
		for _, event := range image.activities[issue.id] {
			if event.Type != "issue.updated" {
				continue
			}
			before := event.Metadata["stateBeforeId"]
			estimate, estimated := event.Metadata["estimateBefore"]
			if before == "" && !estimated {
				continue
			}
			if estimated && estimate == "" {
				raw = append(raw, 2)
				estimate = event.Metadata["estimateBeforePoints"]
			} else {
				raw = append(raw, 1)
			}
			raw = binary.AppendVarint(raw, utcDay(event.CreatedAt).Unix())
			appendString(before)
			appendString(event.Metadata["stateBeforeType"])
			resolved, found := image.states[strings.TrimSpace(before)]
			if found {
				raw = append(raw, 1)
				appendString(resolved.Type)
			} else {
				raw = append(raw, 0)
			}
			appendString(estimate)
		}
		raw = append(raw, 0)
	}
	return sha256.Sum256(raw)
}
