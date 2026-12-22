package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"

	"flow/api/internal/domain"
)

// One save, including alias re-admission. Only an oversized interval
// permits a second proof, and only from a strictly newer certified base.
// Never retain a source, request context or work lease across attempts.
type documentSummaryProbe struct {
	done        bool
	before      copyStamp
	generation  string
	minRevision int64
	minHead     int64
}

// The previous SQL observation can only rule out a candidate. A new
// transaction must still prove every field of the actual suffix.
func (p *documentSummaryProbe) begin(base *coldPublishState) bool {
	if p.done {
		return false
	}
	p.done = true
	if p.generation == "" {
		return true
	}
	if base == nil || base.journal == nil || base.generation != p.generation || base.stamp.workspaceID != p.before.workspaceID {
		return false
	}
	if !metadataStampPrecedes(p.before, base.stamp) || base.stamp.revision < p.minRevision || base.journal.head < p.minHead {
		p.done = false
		return false
	}
	return true
}

func (s *SQLiteStore) documentSummarySource(ctx context.Context, workspace, workspaceID string) *metadataLogicalSource {
	return s.probeDocumentSummary(ctx, workspace, workspaceID, &documentSummaryProbe{})
}

// A lagging summary install may have only a partial image. Never use its
// fields. For each eligible probe, prove that the last independently
// certified snapshot differs from SQL only in project summaries and document titles.
// This private source carries no fence directory, journal cursor or policy
// receipt. The ordinary editor must still check its live stamp and epoch.
func (s *SQLiteStore) probeDocumentSummary(ctx context.Context, workspace, workspaceID string, probe *documentSummaryProbe) *metadataLogicalSource {
	if probe.done {
		return nil
	}
	r := s.metadataResidency
	if !r.requireCoverage || coldIncrementalDisabled.Load() || !s.db.projectSplitReads.Load() {
		probe.done = true
		return documentSourceResult(ctx, "disabled")
	}
	known, ok := knownColdPublication(coldLabelCacheKey{r, workspace})
	if !ok {
		probe.done = true
		return documentSourceResult(ctx, "missing-base")
	}
	base := &coldPublishBase{workspace: workspace, source: known.source, state: known.state}
	defer base.release()
	before := base.state
	retry := probe.generation != ""
	if !probe.begin(before) {
		return nil
	}
	if !base.exactProjectBase() || before.projectPhase != projectSplitComplete ||
		before.stamp.workspaceID != workspaceID || !before.settledProjectJournal(before.journal.head) ||
		!coldPublishPatchShape("projects", base.source, before) {
		return documentSourceResult(ctx, "unverified-base")
	}
	policy, applied, ok := s.residentStamp(workspace)
	// A partial winner can displace either a previously installed
	// directory or a private build. In both cases its unknown revision
	// requires the full policy and commit receipt checks below.
	partial := policy.workspaceID == workspaceID && policy.revision == -1 && applied == 0
	if !ok || policy != before.stamp && !partial && !(known.buildOnly && metadataStampPrecedes(policy, before.stamp)) {
		return documentSourceResult(ctx, "policy")
	}
	checkPolicy := known.buildOnly || partial
	if checkPolicy && workspaceReadPinned(ctx) {
		return documentSourceResult(ctx, "private-base")
	}
	field, _, _ := metadataLogicalField("projects")
	index := base.source.fields[field].documentProjectIndex()
	if index == nil || !index.recordIDs || len(index.rows) != len(before.records["projects"]) {
		return documentSourceResult(ctx, "project-index")
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return documentSourceResult(ctx, "transaction")
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	allowAdvance := func(revision, head int64) {
		if !retry && before.generation != "" && ctx.Err() == nil {
			probe.before, probe.generation = before.stamp, before.generation
			probe.minRevision, probe.minHead = revision, head
			probe.done = false
		}
	}
	n := stamp.revision - before.stamp.revision
	if err != nil || stamp.workspaceID != workspaceID || n <= 0 || n > documentProjectJournalLimit {
		if err == nil && stamp.workspaceID == workspaceID && n > documentProjectJournalLimit {
			allowAdvance(stamp.revision-documentProjectJournalLimit, 0)
		}
		return documentSourceResult(ctx, "revision-window")
	}
	head, err := residentJournalHead(ctx, tx, workspaceID)
	if err != nil || head-before.journal.head < n || head-before.journal.head > documentProjectJournalLimit {
		if err == nil && head-before.journal.head > documentProjectJournalLimit {
			allowAdvance(0, head-documentProjectJournalLimit)
		}
		return documentSourceResult(ctx, "journal-window")
	}
	after := before.projectBoundaryAt(head)
	after.stamp, after.journal.stamp = stamp, stamp
	if after.checkProjectBoundary(ctx, tx, head) != nil {
		return documentSourceResult(ctx, "boundary")
	}
	// Keep only bounded keys and summary replacements across rows. Never
	// hold all eight expanded project bodies through the final transform.
	work := &ResourceRead{store: s}
	defer work.Close()
	if work.reserve(ctx, documentProjectJournalLimit*2*4096) != nil {
		return documentSourceResult(ctx, "work")
	}
	window, err := s.documentSummaryVersions(ctx, tx, before, head)
	if err != nil || window.metadata != n {
		return documentSourceResult(ctx, "interval")
	}
	fields := make(map[int]map[string]reflect.Value)
	documents := make(map[int]map[string]reflect.Value)
	docField, _, _ := metadataLogicalField("documents")
	docIndex := base.source.fields[docField].documentPointIndex()
	for key, version := range window.versions {
		if key.Kind == "documents" {
			ordinal, replacement := base.mixedDocumentFields(ctx, tx, work, docIndex, key, version)
			if replacement == nil {
				return documentSourceResult(ctx, "document-row")
			}
			documents[ordinal] = replacement
			continue
		}
		prior := before.records["projects"][key.ID]
		positions := index.projects[key.ID]
		if prior.physical || prior.version <= 0 || len(positions) != 1 {
			return documentSourceResult(ctx, "project-key")
		}
		ordinal := positions[0]
		if !mixedDocumentOrdinal(before.records["projects"], key.ID, ordinal) {
			return documentSourceResult(ctx, "project-order")
		}
		replacement := base.documentSummaryFields(ctx, tx, work, stamp, index.rows[ordinal].node, key.ID, version, window.linked[key.ID])
		if replacement == nil {
			return documentSourceResult(ctx, "project-row")
		}
		fields[ordinal] = replacement
	}
	if tx.Commit() != nil || base.source.behind.Load() {
		return documentSourceResult(ctx, "snapshot")
	}
	// A raced build can be an exact historical input, never a source
	// lent directly to the editor. The strictly newer, fully checked
	// suffix above leaves every policy field unchanged.
	if checkPolicy && !s.documentPrivatePolicyMatches(ctx, workspace, known, policy, stamp) {
		return documentSourceResult(ctx, "private-base")
	}
	next, err := base.source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "documents" && len(documents) > 0 {
			return portfolioCollection{base: node, fields: documents}, true, nil
		}
		if name == "projects" && len(fields) > 0 {
			return portfolioCollection{base: node, fields: fields}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
	if err != nil {
		return documentSourceResult(ctx, "transform")
	}
	// Re-read lookup fields from the changed frames. The unchanged rows
	// are still shared with the prior index.
	if len(documents) > 0 {
		// The complete row comparison proved IDs, slugs and previous slugs
		// unchanged. Rebind the old index to the replacement frame.
		if _, err = buildDocumentPointIndex(ctx, next.fields[docField], docIndex, nil); err != nil {
			next.Release()
			return documentSourceResult(ctx, "document-index")
		}
	}
	if _, err := buildDocumentProjectIndex(ctx, next, index, nil, false); err != nil || next.setStamp(stamp) != nil {
		next.Release()
		return documentSourceResult(ctx, "index")
	}
	return next
}

// Compare every resident policy input and its derived team directory.
// Record collections are absent in the installed image.
func sameDocumentResidentPolicy(a, b domain.Bootstrap) bool {
	return a.ViewerRole == b.ViewerRole &&
		reflect.DeepEqual(a.Workspace, b.Workspace) &&
		reflect.DeepEqual(a.Viewer, b.Viewer) &&
		reflect.DeepEqual(a.WorkspaceSettings, b.WorkspaceSettings) &&
		reflect.DeepEqual(a.Teams, b.Teams) &&
		reflect.DeepEqual(a.TeamSettings, b.TeamSettings) &&
		reflect.DeepEqual(a.TeamParents, b.TeamParents) &&
		reflect.DeepEqual(a.TeamByID, b.TeamByID) &&
		reflect.DeepEqual(a.TeamByKey, b.TeamByKey) &&
		reflect.DeepEqual(a.TeamChildren, b.TeamChildren)
}

// A document commit installs only the logical image. If the directory
// is private or the resident revision is unknown, its entire projection
// must match the resident one. Decode outside the installation locks.
func (s *SQLiteStore) documentPrivatePolicyMatches(ctx context.Context, workspace string, known coldPublishKnown, stamp, target copyStamp) bool {
	work := &ResourceRead{store: s}
	defer work.Close()
	// The parser lease ended with the journal scan. Bound the projection
	// and the comparison together by the same work limit. Charge both the
	// decoded fields and the rebuilt directories, plus matching scratch.
	remaining := uint64(newMetadataHydrationBudget().work)
	policy, _, err := s.projectLogicalPolicy(ctx, known.source, func(n uint64) error {
		if n > remaining/2 {
			return ErrMetadataWorkBudget
		}
		remaining -= 2 * n
		return work.reserve(ctx, 2*n)
	})
	if err != nil || ctx.Err() != nil || !s.mu.TryRLock() {
		return false
	}
	r := s.metadataResidency
	r.mu.Lock()
	installed := r.logical[workspace]
	same := r.stamps[workspace] == stamp && installed != nil && installed != known.source
	if same && stamp.revision < 0 {
		// An unknown stamp cannot order two installations. The receipt
		// only bounds the winner. Compare all policy fields under mu.
		receipt := installed.committedStamp()
		same = stamp.revision == -1 && r.applied[workspace] == 0 &&
			installed.Stamp() == stamp && installed.behind.Load() &&
			metadataStampPrecedes(known.state.stamp, receipt) &&
			receipt.workspaceID == target.workspaceID && receipt.revision <= target.revision
	}
	r.mu.Unlock()
	current, found, err := s.storedWorkspaceForReadLocked(ctx, workspace)
	match := same && err == nil && found && current.Workspace.ID == stamp.workspaceID && sameDocumentResidentPolicy(policy, current)
	s.mu.RUnlock()
	if !match || ctx.Err() != nil || known.source.behind.Load() {
		return false
	}
	coldPublishKnownMu.Lock()
	defer coldPublishKnownMu.Unlock()
	return coldPublishKnownStates[coldLabelCacheKey{r, workspace}] == known
}

// The parent header, prior project and decoded compact row all have
// per-row lifetimes. Charge the surviving fields to the outer owner.
func (base *coldPublishBase) documentSummaryFields(ctx context.Context, tx *sqlTx, retained *ResourceRead, stamp copyStamp, node metadataLogicalNode, id string, version int64, linked string) map[string]reflect.Value {
	row := &ResourceRead{store: retained.store}
	defer row.Close()
	a := newSmallRecordAttempt(retained.store, tx, row, base.workspace, stamp, base.source)
	p, err := a.beginProjectResourceFence(ctx, id)
	if err != nil || p == nil || p.version != version || p.revision != stamp.revision || p.blob ||
		int64(p.order) != base.state.records["projects"][id].order || p.generation != base.state.generation {
		return nil
	}
	value, err := cycleScheduleNativeValue(ctx, row, node)
	if err != nil {
		return nil
	}
	// A parent-only edit can change nil children to empty arrays.
	// Compare the complete expanded project, never just the header.
	raw, err := row.readCompactProjectPatch(ctx, tx, base.workspace, id, base.state.projectPhase)
	if err != nil {
		return nil
	}
	old, project := value.Interface().(domain.Project), raw.Interface().(domain.Project)
	project.IssueCount = old.IssueCount
	for i := range project.Resources {
		if project.Resources[i].PinnedTeamIDs == nil {
			project.Resources[i].PinnedTeamIDs = []string{}
		}
	}
	old.Summary, old.UpdatedAt = project.Summary, project.UpdatedAt
	fields := map[string]reflect.Value{"Summary": reflect.ValueOf(project.Summary), "UpdatedAt": reflect.ValueOf(project.UpdatedAt)}
	if linked != "" && mixedResourceTitles(old.Resources, project.Resources, linked) {
		keep := boundedDiscussionAttempt{owner: retained}
		if keep.reserveValue(ctx, project.Resources) != nil {
			return nil
		}
		old.Resources = project.Resources
		fields["Resources"] = reflect.ValueOf(project.Resources)
	}
	if !reflect.DeepEqual(old, project) || retained.reserve(ctx, uint64(len(project.Summary))+128) != nil {
		return nil
	}
	return fields
}

// Require a continuous closed interval. Its metadata transactions must
// exhaust the metadata revision difference, including transactions that
// replace a document and the title of a linked resource together.
func (s *SQLiteStore) documentSummaryVersions(ctx context.Context, tx *sqlTx, before *coldPublishState, head int64) (*documentMixedWindow, error) {
	// The journal parser lease ends with its cursor. The transaction and
	// subsequent row readers keep their original, still-live context.
	ctx, release, err := s.tryMetadataWork(ctx, 2<<20, true)
	if err != nil {
		return nil, err
	}
	defer release()
	want := before.generation + ":" + strconv.FormatInt(before.journal.epoch, 10)
	window := &documentMixedWindow{versions: make(map[RecordKey]int64), linked: make(map[string]string)}
	seen := make(map[string]bool)
	budget := newMetadataHydrationBudget()
	err = walkProjectJournal(ctx, tx, before.stamp.workspaceID, before.journal.head, head, func(id string, seq int64, epoch string, raw []byte) error {
		var entry projectJournalEntry
		if id == "" || seen[id] || epoch != want || !consumeSearchJournalChange(&budget, raw) ||
			json.Unmarshal(raw, &entry) != nil || entry.TxID != id || entry.AuthzEpoch != epoch ||
			entry.Seq != "" && entry.Seq != strconv.FormatInt(seq, 10) ||
			!window.accept(before, entry) {
			return errColdPublishInexact
		}
		seen[id] = true
		return nil
	})
	return window, err
}
