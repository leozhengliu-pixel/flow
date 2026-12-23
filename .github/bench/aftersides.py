"""aftersides.py <a|b|c|d> <source root>: changes the checkout of a measuring build. Never committed.
a: main. b: the branch with step marks inside installSave and the origin of every installed copy.
All sides: who misses the index of the documents or of the projects, who builds it, how long, how many headers (counters docIndex.*, projectIndex.*).
b, c, d also: the numbering after a save, its place in the queue and its wait for a connection apart.
c: b, and a save hands both indexes, documents and projects, on to its new copy as main does. d: c without the project scan of the preparation; its name in the reports is E.
All sides also: the search of a project before a project write (projectSearch.*), with the index or through the whole list."""
import os, subprocess, sys
side, root = sys.argv[1], sys.argv[2]
here = os.path.dirname(os.path.abspath(__file__))
def edit(path, pairs):
    text = open(root+'/'+path).read()
    for old, new in pairs:
        assert text.count(old) == 1, (path, text.count(old), old[:70])
        text = text.replace(old, new)
    open(root+'/'+path, 'w').write(text)
subprocess.run([sys.executable, here+'/sides.py', 'b', root], check=True)
if side == 'd': subprocess.run([sys.executable, here+'/sides.py', 'c', root], check=True)
open(root+'/api/internal/store/index_counts.go', 'w').write('''package store

import (
	"context"
	"reflect"
	"runtime"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// callersOf names the functions above the caller, nearest first.
func callersOf(skip, depth int) string {
	pcs := make([]uintptr, depth)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(skip+2, pcs)])
	var names []string
	for {
		frame, more := frames.Next()
		name := frame.Function[strings.LastIndexByte(frame.Function, '/')+1:]
		if _, rest, ok := strings.Cut(name, ")."); ok {
			name = rest
		} else {
			name = strings.TrimPrefix(name, "store.")
		}
		names = append(names, name)
		if !more {
			return strings.Join(names, "<")
		}
	}
}

func (frame metadataLogicalNode) documentPointIndex() *documentPointIndex {
	index := frame.quietDocumentPointIndex()
	if index == nil && frame.typ == reflect.TypeFor[[]domain.Document]() {
		countSave("docIndex.look."+callersOf(1, 2)+".missing", 1)
	}
	return index
}

func (n metadataLogicalNode) documentProjectIndex() *documentProjectIndex {
	index := n.quietDocumentProjectIndex()
	if index == nil && n.typ == reflect.TypeFor[[]domain.Project]() {
		countSave("projectIndex.look."+callersOf(1, 2)+".missing", 1)
	}
	return index
}

// childHeadersThere tells whether the storage still knows where each record of
// the collection begins, so that a walk need not read their headers.
func childHeadersThere(ctx context.Context, frame metadataLogicalNode) bool {
	if frame.source == nil {
		return false
	}
	frame.window = nil
	count, _, err := metadataLogicalCollectionSize(ctx, frame)
	if err != nil {
		return false
	}
	_, found := frame.source.childIndex(frame.offset, frame.size, frame.offset+metadataLogicalCollectionHeaderBytes, count)
	return found
}

func findProjectWriteNode(ctx context.Context, source *metadataLogicalSource, id string) (int, metadataLogicalNode, error) {
	field, _, _ := metadataLogicalField("projects")
	how, began := "index", time.Now()
	if source.fields[field].quietDocumentProjectIndex() == nil {
		how = "list"
	}
	ordinal, node, err := findProjectWriteNodeInner(ctx, source, id)
	name := "projectSearch." + callersOf(1, 1) + "." + how
	countSave(name, 1)
	countSave(name+".nanos", int64(time.Since(began)))
	if err != nil {
		countSave(name+".failed", 1)
	} else if how == "list" {
		countSave(name+".read", int64(ordinal+1))
	}
	return ordinal, node, err
}

func buildDocumentProjectIndex(ctx context.Context, source *metadataLogicalSource, prior *documentProjectIndex, changes []residentRecordChange, checkDisplay bool) (*documentProjectIndex, error) {
	field, _, _ := metadataLogicalField("projects")
	found := source.fields[field].quietDocumentProjectIndex() != nil
	headers := found || childHeadersThere(ctx, source.fields[field])
	began := time.Now()
	index, err := buildDocumentProjectIndexInner(ctx, source, prior, changes, checkDisplay)
	how := "found"
	switch {
	case index == nil:
		how = "none"
	case found:
	case prior != nil && len(prior.rows) == len(index.rows):
		how = "handed"
	default:
		how = "full"
	}
	name := "projectIndex.build." + callersOf(1, 2) + "." + how
	countSave(name, 1)
	countSave(name+".nanos", int64(time.Since(began)))
	if !headers {
		countSave(name+".noChildHeaders", 1)
	}
	if how == "full" {
		countSave(name+".headers", int64(len(index.rows)))
	}
	return index, err
}

func buildDocumentPointIndex(ctx context.Context, frame metadataLogicalNode, prior *documentPointIndex, changes []residentRecordChange) (*documentPointIndex, error) {
	found := frame.quietDocumentPointIndex() != nil
	headers := found || childHeadersThere(ctx, frame)
	began := time.Now()
	index, err := buildDocumentPointIndexInner(ctx, frame, prior, changes)
	how := "found"
	switch {
	case index == nil:
		how = "none"
	case found:
	case prior != nil && len(prior.rows) == len(index.rows):
		how = "handed"
	default:
		how = "full"
	}
	name := "docIndex.build." + callersOf(1, 2) + "." + how
	countSave(name, 1)
	countSave(name+".nanos", int64(time.Since(began)))
	if !headers {
		countSave(name+".noChildHeaders", 1)
	}
	if how == "full" {
		countSave(name+".headers", int64(len(index.rows)))
	}
	return index, err
}
''')
edit('api/internal/store/document_point_index.go', [
    ('func (frame metadataLogicalNode) documentPointIndex() ', 'func (frame metadataLogicalNode) quietDocumentPointIndex() '),
    ('func buildDocumentPointIndex(', 'func buildDocumentPointIndexInner('),
    ('installed := frame.documentPointIndex(); ', 'installed := frame.quietDocumentPointIndex(); ')])
edit('api/internal/store/document_project_index.go', [
    ('func (n metadataLogicalNode) documentProjectIndex() ', 'func (n metadataLogicalNode) quietDocumentProjectIndex() '),
    ('func buildDocumentProjectIndex(', 'func buildDocumentProjectIndexInner('),
    ('if index := frame.documentProjectIndex(); ', 'if index := frame.quietDocumentProjectIndex(); ')])
edit('api/internal/store/project_small_write.go', [('func findProjectWriteNode(', 'func findProjectWriteNodeInner(')])
if side in 'bcd':
    open(root+'/api/internal/store/install_marks.go', 'w').write('''package store

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"
)

type installMarksKey struct{}

// installMarks divides one installSave into steps without a gap: a mark gives
// the time since the last one to its step. Processor time and the time the
// thread was ready but not running come from the kernel.
type installMarks struct {
	began, last         time.Time
	cpu, delay          int64
	steps               []string
	wall, spent, queued map[string]int64
	facts               []string
	result              string
}

func threadTimes() (cpu, delay int64) {
	raw, err := os.ReadFile("/proc/thread-self/schedstat")
	if err != nil {
		return -1, -1
	}
	fields := bytes.Fields(raw)
	if len(fields) < 2 {
		return -1, -1
	}
	cpu, _ = strconv.ParseInt(string(fields[0]), 10, 64)
	delay, _ = strconv.ParseInt(string(fields[1]), 10, 64)
	return cpu, delay
}

func beginInstallMarks(ctx context.Context) (context.Context, *installMarks) {
	runtime.LockOSThread()
	ctx = pprof.WithLabels(ctx, pprof.Labels("step", "install"))
	pprof.SetGoroutineLabels(ctx)
	m := &installMarks{wall: map[string]int64{}, spent: map[string]int64{}, queued: map[string]int64{}, result: "left early"}
	m.cpu, m.delay = threadTimes()
	m.began = time.Now()
	m.last = m.began
	return context.WithValue(ctx, installMarksKey{}, m), m
}

func installMarksFrom(ctx context.Context) *installMarks {
	m, _ := ctx.Value(installMarksKey{}).(*installMarks)
	return m
}

func (m *installMarks) mark(step string) {
	if m == nil {
		return
	}
	now := time.Now()
	cpu, delay := threadTimes()
	if _, known := m.wall[step]; !known {
		m.steps = append(m.steps, step)
	}
	m.wall[step] += int64(now.Sub(m.last))
	m.spent[step] += cpu - m.cpu
	m.queued[step] += delay - m.delay
	m.last, m.cpu, m.delay = now, cpu, delay
}

type numberMarksKey struct{}

// numberMarks follows the numbering after one document save.
type numberMarks struct {
	began               time.Time
	role                string
	queue, probe, ready time.Duration
	sql                 StreamSQL
}

func beginNumberMarks(ctx context.Context, wanted bool) (context.Context, func()) {
	if !wanted {
		return ctx, func() {}
	}
	m := &numberMarks{began: time.Now(), role: "not in the queue"}
	ctx = WithStreamSQL(context.WithValue(ctx, numberMarksKey{}, m), &m.sql)
	return ctx, func() {
		wait := time.Duration(m.sql.Main.Wait.Load() + m.sql.Critical.Wait.Load())
		countSave(fmt.Sprintf("numbering.each|%d|%s|queue=%d probeConnection=%d probe=%d allConnections=%d all=%d", m.began.UnixMicro(), m.role,
			m.queue.Microseconds(), m.probe.Microseconds(), m.ready.Microseconds(), wait.Microseconds(), time.Since(m.began).Microseconds()), 1)
	}
}

func numberQueued(ctx context.Context, role string) {
	if m, _ := ctx.Value(numberMarksKey{}).(*numberMarks); m != nil {
		m.role, m.queue = role, time.Since(m.began)
	}
}

func numberProbed(ctx context.Context) {
	if m, _ := ctx.Value(numberMarksKey{}).(*numberMarks); m != nil && m.ready == 0 {
		m.probe = time.Duration(m.sql.Main.Wait.Load() + m.sql.Critical.Wait.Load())
		m.ready = time.Since(m.began) - m.queue
	}
}

// noteCopyOrigin remembers who installed a copy, and who installed the first
// copy that had this same storage of documents or projects.
func noteCopyOrigin(source *metadataLogicalSource) {
	origin := callersOf(1, 9)
	source.installedBy.Store(&origin)
	for _, name := range []string{"documents", "projects"} {
		if index, _, ok := metadataLogicalField(name); ok && index < len(source.fields) && source.fields[index].source != nil {
			source.fields[index].source.installedBy.CompareAndSwap(nil, &origin)
		}
	}
}

func originText(p *string) string {
	if p == nil {
		return "unknown"
	}
	return *p
}

func (m *installMarks) fact(name string, value any) {
	if m != nil {
		m.facts = append(m.facts, fmt.Sprintf("%s=%v", name, value))
	}
}

func (m *installMarks) end(outer context.Context) {
	m.mark("release")
	parts := []string{strconv.FormatInt(m.began.UnixMicro(), 10), m.result, strings.Join(m.facts, " ")}
	for _, step := range m.steps {
		parts = append(parts, fmt.Sprintf("%s=%d/%d/%d", step, m.wall[step]/1000, m.spent[step]/1000, m.queued[step]/1000))
	}
	pprof.SetGoroutineLabels(outer)
	runtime.UnlockOSThread()
	countSave("install.each|"+strings.Join(parts, "|"), 1)
}
''')
    carry = '' if side == 'b' else '''	if e.saveFence.create == nil {
		field, _, _ := metadataLogicalField("documents")
		if prior := source.fields[field].quietDocumentPointIndex(); prior != nil {
			var changes []residentRecordChange
			for _, change := range e.changes {
				if ordinals := prior.byID[change.id]; change.field == "documents" && len(ordinals) == 1 {
					change.ordinal = ordinals[0]
					changes = append(changes, change)
				}
			}
			if len(changes) > 0 {
				_, _ = buildDocumentPointIndex(ctx, candidate.fields[field], prior, changes)
			}
		}
		marks.mark("carry-documents")
		field, _, _ = metadataLogicalField("projects")
		if prior := source.fields[field].quietDocumentProjectIndex(); prior != nil {
			var changes []residentRecordChange
			for _, change := range e.changes {
				if ordinals := prior.projects[change.id]; change.field == "projects" && len(ordinals) == 1 {
					change.ordinal = ordinals[0]
					changes = append(changes, change)
				}
			}
			if len(changes) > 0 {
				_, _ = buildDocumentProjectIndex(ctx, candidate, prior, changes, false)
			}
		}
		marks.mark("carry-projects")
	}
'''
    edit('api/internal/store/document_save_record_fence.go', [
        ('	"slices"\n	"time"\n', '	"slices"\n	"strings"\n	"time"\n'),
        ('''	final, ready := capture.result()
	if !ready || capture.missedPeer || capture.ownAdvance != 1 || ctx.Err() != nil {
		return
	}
	source, err := s.retainMetadataLogicalSource(ctx, e.workspace)
	if err != nil {
		return
	}
	defer source.Release()
	if source.behind.Load() || source.Stamp() != *capture.base {
		return
	}
	if s.dialect != "sqlite" {
		if stamp, err := readMetadataStamp(ctx, s.db, e.workspace); err != nil || stamp != final {
			return
		}
	}
	candidate, err := e.saveCandidate(ctx, source)
	if err != nil || candidate == nil {
		return
	}
	if candidate.setPublicationStamp(final, final) != nil || !s.writeMu.TryLock() {
		candidate.Release()
		return
	}
	retired := s.swapLogicalCandidate(e.workspace, candidate, source, nil, true, true)
	s.writeMu.Unlock()
''', '''	outer := ctx
	ctx, marks := beginInstallMarks(ctx)
	defer marks.end(outer)
	final, ready := capture.result()
	switch {
	case !ready:
		marks.result = "early: no final revision"
		return
	case capture.missedPeer:
		marks.result = "early: another server in between"
		return
	case capture.ownAdvance != 1:
		marks.result = "early: own advance not 1"
		return
	case ctx.Err() != nil:
		marks.result = "early: request ended"
		return
	}
	source, err := s.retainMetadataLogicalSource(ctx, e.workspace)
	marks.mark("retain")
	if err != nil {
		marks.result = "early: no copy"
		return
	}
	defer source.Release()
	marks.fact("stores", len(source.stores))
	changed := 0
	for _, change := range e.changes {
		if change.field == "projects" {
			changed++
		}
	}
	marks.fact("changedProjects", changed)
	marks.fact("copy", originText(source.installedBy.Load()))
	for _, name := range []string{"documents", "projects"} {
		if field, _, ok := metadataLogicalField(name); ok && source.fields[field].source != nil {
			marks.fact(name+"From", originText(source.fields[field].source.installedBy.Load()))
		}
	}
	if source.behind.Load() {
		marks.result = "early: copy marked behind"
		return
	}
	if source.Stamp() != *capture.base {
		marks.result = "early: copy at another revision"
		return
	}
	if s.dialect != "sqlite" {
		stamp, err := readMetadataStamp(ctx, s.db, e.workspace)
		marks.mark("stamp")
		if err != nil {
			marks.result = "early: revision not read"
			return
		}
		if stamp != final {
			marks.result = "early: revision moved on"
			return
		}
	}
	candidate, err := e.saveCandidate(ctx, source)
	marks.mark("finish")
	if err != nil {
		marks.result = "early: no new copy: " + strings.ReplaceAll(err.Error(), "|", "/")
		return
	}
	if candidate == nil {
		marks.result = "early: no new copy"
		return
	}
	for _, name := range []string{"documents", "projects"} {
		if field, _, ok := metadataLogicalField(name); ok && candidate.fields[field].source != source.fields[field].source {
			marks.fact(name+"Lenders", len(candidate.fields[field].source.lenders))
			marks.fact(name+"Refused", candidate.fields[field].source.refusedLoans.Load())
		}
	}
'''+carry+'''	if candidate.setPublicationStamp(final, final) != nil {
		marks.result = "early: revision not accepted"
		candidate.Release()
		return
	}
	if !s.writeMu.TryLock() {
		marks.mark("lock")
		marks.result = "early: lock taken"
		candidate.Release()
		return
	}
	marks.mark("lock")
	retired := s.swapLogicalCandidate(e.workspace, candidate, source, nil, true, true)
	s.writeMu.Unlock()
	marks.mark("swap")
	marks.result = "installed"
	if retired == candidate {
		marks.result = "copy replaced meanwhile"
	}
'''),
        ('''				index, err := buildDocumentPointIndex(ctx, original, nil, nil)
''', '''				marks := installMarksFrom(ctx)
				marks.mark("walk")
				marks.fact("documentsIndex", original.quietDocumentPointIndex() != nil)
				marks.fact("documentsHeaders", childHeadersThere(ctx, original))
				index, err := buildDocumentPointIndex(ctx, original, nil, nil)
				marks.mark("documents-index")
				if index != nil {
					marks.fact("documents", len(index.rows))
				}
'''),
        ('''				index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
''', '''				marks := installMarksFrom(ctx)
				marks.mark("walk")
				marks.fact("projectsIndex", original.quietDocumentProjectIndex() != nil)
				marks.fact("projectsHeaders", childHeadersThere(ctx, original))
				index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
				marks.mark("projects-index")
				if index != nil {
					marks.fact("projects", len(index.rows))
				}
''')])
    edit('api/internal/store/logical_source_transform.go', [
        ('''		written, err := part.writeAggregateNode(node, 0)
		if err != nil {
			return err
		}
		if written.typ != original.typ {
''', '''		installMarksFrom(ctx).mark("open")
		written, err := part.writeAggregateNode(node, 0)
		installMarksFrom(ctx).mark("write-" + name)
		if err != nil {
			return err
		}
		if written.typ != original.typ {
''')])
if side in 'bcd':
    edit('api/internal/store/event_sequencer.go', [
        ('''	defer cancel()
	byWorkspace := map[string][]string{}
''', '''	defer cancel()
	ctx, counted := beginNumberMarks(ctx, tx.saveStages != nil)
	defer counted()
	byWorkspace := map[string][]string{}
'''),
        ('''		if numbered, err := eventsNumbered(probe, d, ids); err != nil || numbered {
''', '''		numbered, err := eventsNumbered(probe, d, ids)
		numberProbed(ctx)
		if err != nil || numbered {
''')])
    edit('api/internal/store/event_number_queue.go', [
        ('''		q.active[workspace] = group
		q.mu.Unlock()
''', '''		q.active[workspace] = group
		q.mu.Unlock()
		numberQueued(ctx, "first")
'''),
        ('''		case <-g.done:
''', '''		case <-g.done:
			numberQueued(ctx, "numbered by another")
'''),
        ('''		q.mu.Unlock()
	}
	return q.execute(ctx, workspace, group, number)
''', '''		q.mu.Unlock()
	}
	numberQueued(ctx, "behind one group")
	return q.execute(ctx, workspace, group, number)
''')])
    edit('api/internal/store/logical_source.go', [
        ('	committed copyStamp\n', '	committed   copyStamp\n	installedBy atomic.Pointer[string]\n'),
        ('	lenderRefs    int\n', '	lenderRefs    int\n	installedBy   atomic.Pointer[string]\n	refusedLoans  atomic.Int64\n')])
    edit('api/internal/store/logical_borrowed_range.go', [('		metadataLogicalBorrowRefusals.Add(1)\n', '		metadataLogicalBorrowRefusals.Add(1)\n		s.refusedLoans.Add(1)\n')])
    edit('api/internal/store/bounded_recovery.go', [('		residency.logical[workspace] = sources[0]\n', '		residency.logical[workspace] = sources[0]\n		noteCopyOrigin(sources[0])\n')])
    edit('api/internal/store/cold_write.go', [('	r.logical[workspace] = prepared.source\n', '	r.logical[workspace] = prepared.source\n	noteCopyOrigin(prepared.source)\n')])
    edit('api/internal/store/logical_install.go', [('	r.logical[workspace] = candidate\n', '	r.logical[workspace] = candidate\n	noteCopyOrigin(candidate)\n')])
print('aftersides.py: changed for', side)
