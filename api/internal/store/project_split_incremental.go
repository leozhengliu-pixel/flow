package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

// Do not share or mutate the retained directory's original watermark.
// A peer can separately prove the exact same logical image at a later
// sequence by inspecting every intervening transaction.
func (state *coldPublishState) projectBoundaryAt(head int64) *coldPublishState {
	b := &coldPublishState{workspace: state.workspace, stamp: state.stamp, projectPhase: state.projectPhase, generation: state.generation}
	j := *state.journal
	j.state, j.head = b, head
	b.journal = &j
	return b
}

func (source *metadataLogicalSource) pinProjectBoundary(state *coldPublishState) {
	if state.projectPhase >= projectSplitCompact && state.journal != nil && state.stamp == source.Stamp() {
		source.projectBoundary.CompareAndSwap(nil, state.projectBoundaryAt(state.journal.head))
	}
}

// A full recovery can succeed when the optional incremental directory is
// disabled or its root exceeds the size limit. Still require independent
// evidence of the phase, coverage and settled head in the original snapshot.
func (s *SQLiteStore) pinRecoveredProjectBoundary(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource) {
	if !s.db.projectSplitReads.Load() {
		return
	}
	stamp := source.Stamp()
	phase, err := s.coldProjectPhase(ctx, tx, stamp)
	if err != nil || phase < projectSplitCompact {
		return
	}
	state := &coldPublishState{workspace: workspace, stamp: stamp, projectPhase: phase}
	state.generation, err = residentJournalGeneration(ctx, tx)
	if err != nil || state.generation == "" || state.readFieldVersions(ctx, tx, workspace) != nil || state.journal == nil {
		return
	}
	if state.checkProjectBoundary(ctx, tx, state.journal.head) == nil {
		source.pinProjectBoundary(state)
	}
}

var (
	errUnverifiedCompactSource = coldPublishInexact("unverified compact source")
	errProjectBoundaryChanged  = coldPublishInexact("project journal boundary changed")
)

// A compact baseline must come from a verified recovery or a prior proof.
// An equal revision alone says nothing about independent content rows.
func (b *coldPublishBase) exactProjectBase() bool {
	state := b.state
	return state != nil && state.journal != nil && state.projectPhase >= projectSplitCompact && state.workspace == b.workspace &&
		state.stamp == b.source.Stamp() && state == b.source.fenceState.Load() && !b.source.behind.Load()
}

func (s *SQLiteStore) checkKnownProjectReuse(ctx context.Context, tx *sqlTx, stamp copyStamp, base *coldPublishBase, source *metadataLogicalSource) error {
	phase, err := s.coldProjectPhase(ctx, tx, stamp)
	if err != nil {
		return err
	}
	if phase < projectSplitCompact && base.state.projectPhase < projectSplitCompact {
		return nil
	}
	if source != base.source || !base.exactProjectBase() || base.state.projectPhase != phase || base.state.stamp != stamp {
		return errUnverifiedCompactSource
	}
	head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
	if err != nil {
		return err
	}
	return base.checkProjectReuseAt(ctx, tx, head, s)
}

// A commit outside the metadata directory (for example an issue edit)
// can move the head at the same revision. Prove the intervening journal
// contains no project changes. Never move the retained source's own head.
func (b *coldPublishBase) checkProjectReuseAt(ctx context.Context, tx *sqlTx, head int64, s *SQLiteStore) error {
	if err := b.state.checkProjectBoundary(ctx, tx, head); err != nil {
		return err
	}
	if head == b.state.journal.head {
		return nil
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	return b.verifyProjectInterval(ctx, tx, b.state, head, owner)
}

// Use one observation for all inputs, including on the final live check.
// The ordinary metadata stamp and journal head may both stay unchanged
// across a phase transition or a committed but unnumbered child edit.
func (state *coldPublishState) checkProjectBoundary(ctx context.Context, reader metadataRowReader, head int64) error {
	return state.validateProjectBoundary(ctx, reader, head, nil, nil)
}

// The preparation snapshot and the final publication probe must check
// the same journal, phase and authorization predicates. Compare the raw
// generation in Go so a case-insensitive database collation cannot match
// a different journal generation.
const projectBoundaryColumns = `,
		EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL),
		EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?),
		(SELECT COUNT(*) FROM workspace_record_journal_heads WHERE workspace_id=? AND head=? AND pruned BETWEEN 0 AND head),
		(SELECT COUNT(*) FROM project_split_state WHERE workspace_id=? AND phase=?),
		COALESCE((SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1),''),
		COALESCE((SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?),0)`

type projectBoundaryProbe struct {
	pending, events bool
	headOK, phase   int
	generation      string
	epoch           int64
}

func (state *coldPublishState) appendProjectBoundaryArgs(args []any, head int64) []any {
	id := state.stamp.workspaceID
	return append(args, id, id, id, head, id, state.projectPhase, id)
}

func (b *projectBoundaryProbe) appendDest(dest []any) []any {
	return append(dest, &b.pending, &b.events, &b.headOK, &b.phase, &b.generation, &b.epoch)
}

func (state *coldPublishState) settledProjectJournal(head int64) bool {
	j := state.journal
	return j != nil && j.state == state && j.stamp == state.stamp && j.workspace == state.workspace && j.head >= 0 && head >= j.head &&
		j.generation != "" && j.generation == state.generation && j.epoch >= 0 && j.stamp.revision >= 0
}

// Only the preparation snapshot may propose a new epoch. The final live
// probe still checks every input, including the exact proposed epoch.
func (b *projectBoundaryProbe) matches(j *recordFenceJournal, head int64, observed *int64) bool {
	if b.pending || b.events || b.headOK != 1 || b.phase != 1 || b.generation != j.generation || b.epoch < j.epoch || b.epoch != j.epoch && (observed == nil || head == j.head) {
		return false
	}
	if observed != nil {
		*observed = b.epoch
	}
	return true
}

func (state *coldPublishState) validateProjectBoundary(ctx context.Context, reader metadataRowReader, head int64, observed *int64, pending *bool) error {
	if !state.settledProjectJournal(head) {
		return coldPublishInexact("unsettled project journal")
	}
	coverage, args := recordJournalCoverageSQL(reader, state.workspace)
	query := "SELECT " + metadataStampColumns + ", (" + coverage + ")" + projectBoundaryColumns + " FROM workspace_states WHERE workspace_key=?"
	args = append([]any{state.workspace, cacheKindMetadata}, args...)
	args = state.appendProjectBoundaryArgs(args, head)
	var stamp copyStamp
	var gaps int
	var probe projectBoundaryProbe
	dest := probe.appendDest([]any{&stamp.workspaceID, &stamp.revision, &gaps})
	err := reader.QueryRowContext(ctx, query, append(args, state.workspace)...).Scan(dest...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && stamp == state.stamp && gaps == 0 && pending != nil && probe.pending {
		// Report only an isolated numbering delay. The snapshot still
		// fails validation and cannot authorize a policy advance.
		check := probe
		check.pending = false
		*pending = check.matches(state.journal, head, nil)
	}
	if err != nil || stamp != state.stamp || gaps != 0 || !probe.matches(state.journal, head, observed) {
		return errProjectBoundaryChanged
	}
	return nil
}

// Reuse only the logical image. The caller must read policy in this
// snapshot and revalidate this candidate when publishing it.
func (b *coldPublishBase) nextProjectBoundary(ctx context.Context, tx *sqlTx, head int64, s *SQLiteStore) (*coldPublishState, error) {
	var epoch int64
	var pending bool
	if err := b.state.validateProjectBoundary(ctx, tx, head, &epoch, &pending); err != nil {
		if pending && b.peerPolicy && b.peerRetry != nil && b.source.projectBoundary.Load() == b.state &&
			!b.source.behind.Load() && b.source.Stamp() == b.state.stamp {
			waiting, queueErr := b.state.journal.projectQueuePending(ctx, tx, nil)
			if queueErr != nil {
				return nil, queueErr
			}
			if waiting {
				if trace := workspaceReloadTrace(ctx); trace != nil {
					trace.RaceNumbering++
				}
				return nil, errResidentReloadRace
			}
		}
		return nil, err
	}
	if head == b.state.journal.head {
		return b.state, nil
	}
	candidate := b.state.projectBoundaryAt(head)
	candidate.journal.epoch = epoch
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := b.verifyProjectInterval(ctx, tx, candidate, head, owner); err != nil {
		return nil, err
	}
	return candidate, nil
}

func (p *preparedColdPublication) checkProjectInstall(ctx context.Context, s *SQLiteStore) error {
	if p.state.projectPhase < projectSplitCompact {
		return nil
	}
	if p.state.journal == nil || p.state.journal.head != p.head {
		return errResidentReloadRace
	}
	err := p.state.checkProjectBoundary(ctx, s.db, p.head)
	if errors.Is(err, errColdPublishInexact) {
		return errResidentReloadRace
	}
	return err
}

// A point insert may replace a stale installation with a partial patch.
// The patch supplies only a lower bound on the SQL revision, never data.
// The original directory must still prove its own fence and full interval.
func (b *coldPublishBase) allowProjectHistory(installed *metadataLogicalSource, policy copyStamp, head int64) {
	if installed != b.source {
		if !b.source.behind.Load() || b.state == nil {
			return
		}
		original := b.state.stamp
		unknown := copyStamp{workspaceID: original.workspaceID, revision: -1}
		// A first member edit can replace the policy along with the partial
		// source. Neither is evidence for any field. Use only the commit
		// floor and derive both replacements from the certified directory.
		partial := policy == unknown && head == 0 && installed.behind.Load()
		if (policy != original && !partial) || installed.Stamp() != unknown ||
			!metadataStampPrecedes(original, installed.committedStamp()) {
			return
		}
		b.historyFloor = installed.committedStamp()
	}
	b.projectHistory = true
}

// A failed local installation can mark a retained, immutable publication
// behind. It cannot serve a read. A bounded refresh can derive a new source
// from its original fence after proving the entire intervening journal.
// Never borrow a later cursor, or treat a partial patch as a publication.
func (b *coldPublishBase) historicalProjectBase(after *coldPublishState) bool {
	if after.journal == nil {
		return false
	}
	boundary := b.projectHistoryBoundary()
	return boundary != nil && boundary.head < after.journal.head && boundary.epoch <= after.journal.epoch
}

// The boundary is historical evidence only. A queued change may still
// have no sequence, but installation requires a strictly newer settled head.
func (b *coldPublishBase) projectHistoryBoundary() *recordFenceJournal {
	if !b.projectHistory || !b.boundedCatchUp || b.peerPolicy || !b.source.behind.Load() {
		return nil
	}
	old := b.state
	if old == nil || old.journal == nil || old.projectPhase != projectSplitComplete ||
		old.workspace != b.workspace || old.stamp.workspaceID == "" || b.source.Stamp() != old.stamp ||
		b.source.committedStamp() != old.stamp || b.source.fenceState.Load() != old || !old.settledProjectJournal(old.journal.head) {
		return nil
	}
	boundary := b.source.projectBoundary.Load()
	if boundary == nil || boundary.workspace != old.workspace || boundary.stamp != old.stamp ||
		boundary.projectPhase != old.projectPhase || boundary.generation != old.generation ||
		boundary.journal == nil || !boundary.settledProjectJournal(boundary.journal.head) ||
		boundary.journal.head < old.journal.head || boundary.journal.epoch < old.journal.epoch {
		return nil
	}
	return boundary.journal
}

// The two settled heads delimit a complete set of committed transactions.
// Require a live parent update in the very same transaction as each child
// update. A later edit of that project cannot cover a child-only commit.
func (b *coldPublishBase) verifyProjectChanges(ctx context.Context, tx *sqlTx, after *coldPublishState, owner *ResourceRead) error {
	before := b.state
	exact := b.exactProjectBase()
	if (!exact && !b.historicalProjectBase(after)) || before.projectPhase != after.projectPhase || before.journal == nil || after.journal == nil ||
		before.generation != after.generation || before.stamp.workspaceID != after.stamp.workspaceID ||
		before.stamp.revision >= after.stamp.revision || before.journal.epoch > after.journal.epoch {
		return coldPublishInexact("project baseline changed")
	}
	return b.verifyProjectInterval(ctx, tx, after, after.journal.head, owner)
}

const projectJournalWindow = 100

// Each decoded change costs at least journalChangeBaseWork. The actual byte
// and work limits still apply to the entire interval, including all pages.
func projectJournalCapacity() int64 {
	return int64(newMetadataHydrationBudget().work / journalChangeBaseWork)
}

// Re-seek from the last proved sequence in the same snapshot. Read one
// extra sequence to detect duplicates at page boundaries and past the head.
// A nil visit only checks continuity for a pending numbering attempt.
func walkProjectJournal(ctx context.Context, tx *sqlTx, id string, start, head int64, visit func(string, int64, string, []byte) error) error {
	return walkProjectJournalFrom(ctx, tx, id, start, start, head, visit)
}

// Only the seek position may advance. Keep the original retention floor
// and interval cap even when a prefix has already been certified.
func walkProjectJournalFrom(ctx context.Context, tx *sqlTx, id string, start, cursor, head int64, visit func(string, int64, string, []byte) error) error {
	if start < 0 || cursor < start || head < cursor || head-start > projectJournalCapacity() {
		return coldPublishInexact("project journal outside window")
	}
	for {
		end := cursor + min(int64(projectJournalWindow), head-cursor)
		limit := end - cursor + 1
		var rows *sql.Rows
		var err error
		if visit == nil {
			rows, err = tx.QueryContext(ctx, `SELECT seq FROM record_journal WHERE workspace_id=? AND seq>? ORDER BY seq LIMIT ?`, id, cursor, limit)
		} else {
			rows, err = tx.QueryContext(ctx, `SELECT j.id,j.seq,j.authz_epoch,CASE WHEN j.seq<=? AND `+metadataByteLength(tx.dialect, "j.payload")+`<=? THEN j.payload END
				FROM record_journal j JOIN workspace_record_journal_heads h ON h.workspace_id=j.workspace_id
				WHERE j.workspace_id=? AND h.head=? AND h.pruned<=? AND j.seq>? ORDER BY j.seq LIMIT ?`,
				end, recordJournalMaxBytes, id, head, start, cursor, limit)
		}
		if err != nil {
			return err
		}
		if err := readProjectJournalPage(ctx, rows, cursor, end, head, visit); err != nil {
			return err
		}
		if end == head {
			return nil
		}
		cursor = end
	}
}

func readProjectJournalPage(ctx context.Context, rows *sql.Rows, next, end, head int64, visit func(string, int64, string, []byte) error) error {
	defer rows.Close()
	for rows.Next() {
		var id, epoch string
		var seq int64
		var raw []byte
		var err error
		if visit == nil {
			err = rows.Scan(&seq)
		} else {
			err = rows.Scan(&id, &seq, &epoch, &raw)
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if next >= head || seq != next+1 {
			return coldPublishInexact("project journal gap")
		}
		if seq <= end && visit != nil {
			if err := visit(id, seq, epoch, raw); err != nil {
				return err
			}
		}
		next = seq
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if end < head {
		end++
	}
	if next != end {
		return coldPublishInexact("project journal gap")
	}
	return nil
}

// The record directory remains pinned to the original source. Its project
// boundary can move only after proving that no project or child changed
// at that revision. Use it solely to avoid rereading those transactions.
func (b *coldPublishBase) projectJournalCursor(head int64) int64 {
	old := b.state
	start := old.journal.head
	if !b.boundedCatchUp || !b.exactProjectBase() || !old.settledProjectJournal(head) {
		return start
	}
	next := b.source.projectBoundary.Load()
	if next == nil || next.stamp != old.stamp || next.workspace != old.workspace ||
		next.projectPhase != old.projectPhase || next.generation != old.generation ||
		!next.settledProjectJournal(head) || next.journal.epoch != old.journal.epoch ||
		next.journal.head <= start || next.journal.head >= head {
		return start
	}
	return next.journal.head
}

// Private to one peer reload in its build slot. No policy or candidate
// is published here. The initial boundary is immutable and unique to its
// logical source. A new installation or epoch cannot inherit this proof.
type projectPeerRetry struct {
	boundary *coldPublishState
	head     int64
	left     metadataHydrationBudget
}

func (b *coldPublishBase) verifyProjectInterval(ctx context.Context, tx *sqlTx, after *coldPublishState, head int64, owner *ResourceRead) error {
	before := b.state
	sameRevision := before.stamp == after.stamp
	start := before.journal.head
	// An independent peer has no access to the archiver's local
	// checkpoints. It can prove the entire interval before installing
	// policy, under the same aggregate limits as the archive worker.
	// Direct page application and locked writers stay single-page.
	paged := b.boundedCatchUp && !sameRevision || b.peerPolicy && sameRevision
	if start < 0 || head <= start || head-start > projectJournalCapacity() || head-start > projectJournalWindow && !paged {
		return coldPublishInexact("project journal outside window")
	}
	release, err := owner.retain(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	proof := projectChangeProof{before: before, verifyFinalContent: !sameRevision, latest: make(map[RecordKey]int64)}
	budget := newMetadataHydrationBudget()
	seen := make(map[string]bool)
	epochProved := before.journal.epoch == after.journal.epoch
	cursor := start
	retry := b.peerRetry
	reusable := sameRevision && b.peerPolicy && epochProved && retry != nil
	if !sameRevision {
		cursor = b.projectJournalCursor(head)
	} else if reusable && retry.boundary == before && start < retry.head && retry.head < head {
		// Keep the original prune floor, capacity and aggregate charge.
		// Journal IDs are primary keys and sequenced rows are immutable.
		cursor, budget = retry.head, retry.left
	}
	err = walkProjectJournalFrom(ctx, tx, after.stamp.workspaceID, start, cursor, head, func(id string, seq int64, epoch string, raw []byte) error {
		generation, number, _ := strings.Cut(epoch, ":")
		authority, parseErr := strconv.ParseInt(number, 10, 64)
		var change projectJournalEntry
		if id == "" || seen[id] || generation != after.generation ||
			parseErr != nil || authority < before.journal.epoch || authority > after.journal.epoch ||
			len(raw) == 0 {
			return coldPublishInexact("incomplete project change")
		}
		if paged && consumeIssueJournalTriple(&budget, raw, id, epoch) {
			seen[id] = true
			return nil
		}
		if !consumeSearchJournalChange(&budget, raw) || json.Unmarshal(raw, &change) != nil ||
			change.TxID != id || change.AuthzEpoch != epoch || change.Seq != "" && change.Seq != strconv.FormatInt(seq, 10) ||
			!proof.acceptEntry(change) {
			return coldPublishInexact("incomplete project change")
		}
		if authority == after.journal.epoch && slices.Contains(change.Invalidations, "authz") {
			epochProved = true
		}
		seen[id] = true
		return nil
	})
	if err != nil {
		return err
	}
	if sameRevision {
		if !epochProved {
			return coldPublishInexact("unproven permission epoch")
		}
		if len(proof.latest) != 0 {
			return coldPublishInexact("project change at unchanged revision")
		}
		if reusable {
			// With no project keys or epoch transition the next pass
			// only needs the suffix, followed by all live install checks.
			*retry = projectPeerRetry{boundary: before, head: head, left: budget}
		}
		return nil
	}
	if !proof.matchesDirectory(after, "projects") || !proof.matchesDirectory(after, projectMilestoneField) {
		return coldPublishInexact("project journal gap")
	}
	return proof.checkContentVersions(ctx, tx)
}

// Only the journal writer can distinguish a side-table event from
// a workspace invalidation that conceals omitted or oversized records.
// Preserve the public invalidation for all other consumers.
type projectJournalEntry struct {
	CommittedChange
	EventOnly bool `json:"eventOnly"`
}

func (p *projectChangeProof) acceptEntry(entry projectJournalEntry) bool {
	if entry.EventOnly {
		return len(entry.Records) == 0 && len(entry.Invalidations) == 1 && entry.Invalidations[0] == "workspace"
	}
	return p.accept(entry.CommittedChange)
}

type projectChangeProof struct {
	verifyFinalContent bool
	before             *coldPublishState
	latest             map[RecordKey]int64
}

func (p *projectChangeProof) accept(change CommittedChange) bool {
	if len(change.Records)+len(change.Invalidations) == 0 {
		return false
	}
	for _, kind := range change.Invalidations {
		if kind != "authz" {
			return false
		}
	}
	parents := map[string]bool{}
	seen := map[RecordKey]bool{}
	for _, d := range change.Records {
		key := d.Key
		version, err := strconv.ParseInt(d.Version, 10, 64)
		if err != nil || version <= 0 || key.Kind == "" || key.ID == "" {
			return false
		}
		switch key.Kind {
		case "projects":
			parents[key.ID] = true
		case projectMilestoneField, projectCommentKind, projectRevisionKind, projectProgressKind:
		default:
			continue
		}
		if d.Deleted || seen[key] {
			return false
		}
		seen[key] = true
		last := p.latest[key]
		if last == 0 && (key.Kind == "projects" || key.Kind == projectMilestoneField) {
			record, exists := p.before.records[key.Kind][key.ID]
			last = record.version
			if key.Kind == "projects" && exists && last <= 0 {
				return false
			}
		}
		// The parent and milestone directories are complete. Decline a
		// version jump, including a delete/recreate coalesced in one delta.
		if (last > 0 || key.Kind == "projects" || key.Kind == projectMilestoneField) && version != last+1 {
			return false
		}
		p.latest[key] = version
	}
	// A new project needs its initial progress record. After creation
	// a parent-only edit can be proved by checking the final progress
	// version in the same snapshot, even if a worker ran between edits.
	for id := range parents {
		if _, exists := p.before.records["projects"][id]; !exists && !p.acceptInsertedProject(id, seen) {
			return false
		}
	}
	for key := range seen {
		if key.Kind == "projects" {
			continue
		}
		owner := projectChangeOwner(key)
		if !parents[owner] {
			return false
		}
		if _, exists := p.before.records["projects"][owner]; !exists && key.Kind != projectProgressKind {
			return false
		}
	}
	return true
}

func projectChangeOwner(key RecordKey) string {
	if key.Kind == projectMilestoneField {
		// A hashed locator has no reversible ownership evidence.
		length, rest, _ := strings.Cut(key.ID, ":")
		n, err := strconv.Atoi(length)
		if err != nil || n <= 0 || n >= len(rest) || rest[n] != ':' {
			return ""
		}
		project, id := rest[:n], rest[n+1:]
		if !validMilestoneRowID(project) || !validMilestoneRowID(id) || key != projectMilestoneKey(project, id) {
			return ""
		}
		return project
	}
	var pair [2]string
	if json.Unmarshal([]byte(key.ID), &pair) != nil || !validProjectChildID(pair[0]) || !validProjectChildID(pair[1]) {
		return ""
	}
	canonical, _ := json.Marshal(pair)
	if key.ID != string(canonical) || key.Kind == projectProgressKind && key != projectSplitProgressKey(pair[0]) {
		return ""
	}
	return pair[0]
}

func (p *projectChangeProof) matchesDirectory(after *coldPublishState, field string) bool {
	before, now := p.before.records[field], after.records[field]
	for id := range before {
		if _, ok := now[id]; !ok {
			return false
		}
	}
	for id, current := range now {
		key := RecordKey{field, id}
		if current != before[id] && p.latest[key] != current.version {
			return false
		}
	}
	for key, v := range p.latest {
		if key.Kind == field && now[key.ID].version != v {
			return false
		}
	}
	return true
}

// Query only changed content keys. Unlike a writer's fence, this probe
// must remain a consistent read, including on MySQL.
func (p *projectChangeProof) checkContentVersions(ctx context.Context, tx *sqlTx) error {
	var keys []RecordKey
	for key := range p.latest {
		if key.Kind != "projects" && key.Kind != projectMilestoneField {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if len(keys) > MetadataRecordBatchMaxKeys {
		return coldPublishInexact("too many project child keys")
	}
	where, args := recordFencePredicate(p.before.workspace, keys, tx.dialect == "sqlite")
	rows, err := tx.QueryContext(ctx, "SELECT field,record_key,version,deleted FROM record_versions WHERE "+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var key RecordKey
		var version int64
		var deleted int
		if err := rows.Scan(&key.Kind, &key.ID, &version, &deleted); err != nil {
			return err
		}
		if version <= 0 || deleted != 0 || p.latest[key] != version {
			return coldPublishInexact("ambiguous project child version")
		}
		delete(p.latest, key)
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(keys) {
		return coldPublishInexact("missing project child version")
	}
	return nil
}

func (r *ResourceRead) readCompactProjectPatch(ctx context.Context, tx *sqlTx, workspace, key string, phase int) (reflect.Value, error) {
	spool, err := newMetadataLogicalRecordSpool(r.store.metadataLogicalScratchContext(ctx, workspace))
	if err != nil {
		return reflect.Value{}, err
	}
	defer spool.Close()
	if err := r.writeExpandedProject(ctx, tx, workspace, key, phase, spool); err != nil {
		return reflect.Value{}, err
	}
	if spool.bytes > metadataRecoveryRecordBytes() {
		return reflect.Value{}, ErrMetadataWorkBudget
	}
	raw, err := largeRowPartBytes(ctx, r, legacySessionSpoolPart(spool), 1)
	if err != nil {
		return reflect.Value{}, err
	}
	cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return reflect.Value{}, err
	}
	if err := r.reserve(ctx, cost); err != nil {
		return reflect.Value{}, err
	}
	value, err := decodeColdPublishRow(raw, reflect.TypeFor[domain.Project]())
	if err != nil {
		return reflect.Value{}, err
	}
	if value.Interface().(domain.Project).ID != key {
		return reflect.Value{}, errProjectSplitMismatch
	}
	return value, nil
}

const journalChangeBaseWork = 4096

// CommittedChange decodes into typed slices. Charge the encoded bytes,
// strings and decoder scratch, plus space for slice growth, the coalesced
// page and its key map per array element. Count even nulls before decoding.
// Object members do not allocate separate maps in RecordDelta or RecordKey.
func consumeSearchJournalChange(b *metadataHydrationBudget, raw []byte) bool {
	if len(raw) > b.bytes {
		return false
	}
	work := journalChangeBaseWork + 8*len(raw)
	var parent [64]byte
	depth := 0
	quoted, escape := false, false
	for _, c := range raw {
		if quoted {
			if escape {
				escape = false
			} else if c == '\\' {
				escape = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		switch c {
		case '"':
			quoted = true
		case '[', '{':
			if depth == len(parent) {
				return false
			}
			parent[depth] = c
			depth++
			if c == '[' {
				work += 1024
			}
		case ']', '}':
			if depth == 0 {
				return false
			}
			depth--
		case ',':
			if depth > 0 && parent[depth-1] == '[' {
				work += 1024
			}
		}
	}
	if work > b.work {
		return false
	}
	b.bytes -= len(raw)
	b.work -= work
	return true
}
