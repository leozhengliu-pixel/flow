package store

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"

	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"
)

const projectSplitCompactKey = "_flowProjectSplit"

// The three counters are independent of the progress row. Keep the order
// stable. The mask from projectSplitExactProgress precedes the serial.
type projectSplitCompactMarker struct {
	shape  projectSplitParentShape
	mask   uint8
	serial uint64
	v2     bool
	flags  uint8 // creator presence bits only, independent of progress
}

func (m *projectSplitCompactMarker) counters() [3]struct {
	count *int
	null  *bool
} {
	return [3]struct {
		count *int
		null  *bool
	}{
		{&m.shape.comments, &m.shape.commentsNil},
		{&m.shape.revisions, &m.shape.revisionsNil},
		{&m.shape.milestones, &m.shape.milestonesNil},
	}
}

func (m projectSplitCompactMarker) wire() (string, error) {
	if m.mask >= 1<<6 || m.flags&^displayFlags != 0 || !m.v2 && m.flags != 0 {
		return "", errProjectSplitMismatch
	}
	var data [21]byte
	for i, c := range m.counters() {
		if *c.count < 0 || *c.count > metadataLogicalFrameBytes || *c.null && *c.count != 0 {
			return "", errProjectSplitMismatch
		}
		n := uint32(*c.count)
		if *c.null {
			n = math.MaxUint32
		}
		binary.BigEndian.PutUint32(data[4*i:], n)
	}
	data[12] = m.mask | m.flags
	binary.BigEndian.PutUint64(data[13:], m.serial)
	prefix := `"v1:`
	if m.v2 {
		prefix = `"v2:`
	}
	return prefix + hex.EncodeToString(data[:]) + `"`, nil
}

func parseProjectSplitCompactMarker(p legacySessionJSONPart) (projectSplitCompactMarker, error) {
	var empty, m projectSplitCompactMarker
	var raw [47]byte
	if p.size != int64(len(raw)) {
		return empty, errProjectSplitMismatch
	}
	if _, err := p.input.ReadAt(raw[:], p.start); err != nil {
		return empty, err
	}
	var data [21]byte
	if _, err := hex.Decode(data[:], raw[4:46]); err != nil {
		return empty, errProjectSplitMismatch
	}
	for i, c := range m.counters() {
		n := binary.BigEndian.Uint32(data[4*i:])
		switch {
		case n == math.MaxUint32:
			*c.null = true
		case n > metadataLogicalFrameBytes:
			return empty, errProjectSplitMismatch
		default:
			*c.count = int(n)
		}
	}
	m.mask = data[12]
	if raw[2] == '2' {
		m.v2 = true
		m.flags = m.mask & displayFlags
		m.mask &^= displayFlags
	}
	m.serial = binary.BigEndian.Uint64(data[13:])
	// Only the canonical spelling is accepted, including version and case.
	if wire, err := m.wire(); err != nil || wire != string(raw[:]) {
		return empty, errProjectSplitMismatch
	}
	return m, nil
}

type projectSplitCompactIndex struct {
	marker   projectSplitCompactMarker
	compact  bool
	ordinary []projectSplitHeaderSpan
	display  *projectSplitDisplayRefs
	fields   map[string]legacySessionJSONPart
}

type projectSplitHeaderSpan struct {
	legacySessionJSONPart
	role bool
}

func isProjectSplitChildField(name string) bool {
	switch name {
	case "comments", "descriptionRevisions", "milestones", "_flowProgressCompact":
		return true
	}
	for _, field := range projectProgressJSONFields {
		if name == field {
			return true
		}
	}
	return false
}

// The caller holds the parser allowance and the immutable spool through
// the last use of these spans. No raw value is normalized by a SQL JSON
// conversion or a domain.Project round trip.
func projectSplitCompactHeader(ctx context.Context, part legacySessionJSONPart, id string, phase int) (*projectSplitCompactIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validProjectChildID(id) || part.input == nil || part.size <= 0 || part.start < 0 || part.start > math.MaxInt64-part.size {
		return nil, ErrMetadataRecordQuery
	}
	if part.size > metadataLogicalFrameBytes {
		return nil, ErrMetadataWorkBudget
	}
	if phase != projectSplitCompact && phase != projectSplitComplete {
		return nil, ErrConcurrentWrite
	}
	if _, reserved := projectSplitParentNames[`"leadId"`]; reserved {
		return nil, errProjectSplitMismatch
	}
	if _, reserved := projectSplitParentNames[`"`+projectSplitCompactKey+`"`]; reserved {
		return nil, errProjectSplitMismatch
	}
	valid := transform.NewReader(part.reader(), encoding.UTF8Validator)
	s := metadataCollectionScanner{ctx: ctx, offset: part.start, input: bufio.NewReaderSize(valid, metadataRecordChunkBytes)}
	if err := s.spaces(); err != nil {
		return nil, err
	}
	index := &projectSplitCompactIndex{fields: make(map[string]legacySessionJSONPart, len(projectSplitParentNames))}
	var keyBytes [128]byte
	children := false
	err := s.object(func(key, value metadataCollectionRange) error {
		if key.size < 2 || key.size > int64(len(keyBytes)) {
			return errProjectSplitMismatch
		}
		raw := keyBytes[:key.size]
		if _, err := part.input.ReadAt(raw, key.offset); err != nil {
			return err
		}
		p := legacySessionJSONPart{part.input, value.offset, value.size}
		if string(raw) == `"`+projectSplitCompactKey+`"` {
			if index.compact {
				return errProjectSplitMismatch
			}
			m, err := parseProjectSplitCompactMarker(p)
			if err != nil {
				return err
			}
			index.compact, index.marker = true, m
			return nil
		}
		name, ok := projectSplitParentNames[string(raw)]
		if string(raw) == `"leadId"` {
			name, ok = "leadId", true
		}
		if !ok {
			return errProjectSplitMismatch
		}
		if _, seen := index.fields[name]; seen {
			return errProjectSplitMismatch
		}
		index.fields[name] = p
		if isProjectSplitChildField(name) {
			children = true
		} else {
			role := name == "lead" || name == "creator" || name == "creatorId" || name == "leadId"
			index.ordinary = append(index.ordinary, projectSplitHeaderSpan{legacySessionJSONPart{part.input, key.offset, value.offset - key.offset + value.size}, role})
		}
		return nil
	}, 0)
	if err == nil {
		err = s.end()
	}
	if err != nil {
		return nil, errors.Join(errProjectSplitMismatch, err)
	}
	if s.offset != part.start+part.size || index.fields["teamIds"].input == nil {
		return nil, errProjectSplitMismatch
	}
	key, err := projectBackfillID(index.fields["id"])
	if err != nil || key != id {
		return nil, errors.Join(errProjectSplitMismatch, err)
	}
	if omitted, ok := index.fields["descriptionOmitted"]; ok {
		var raw [5]byte
		if omitted.size != 5 {
			return nil, errProjectSplitMismatch
		}
		if _, err := part.input.ReadAt(raw[:], omitted.start); err != nil {
			return nil, err
		}
		if string(raw[:]) != "false" {
			return nil, errProjectSplitMismatch
		}
	}
	if index.compact {
		if children {
			return nil, errProjectSplitMismatch
		}
	} else if phase == projectSplitComplete || index.fields["comments"].input == nil || index.fields["descriptionRevisions"].input == nil || index.fields["milestones"].input == nil {
		return nil, errProjectSplitMismatch
	}
	if index.marker.v2 {
		if err := index.parseDisplay(); err != nil {
			return nil, err
		}
	} else if index.fields["leadId"].input != nil {
		return nil, errProjectSplitMismatch
	}
	if err := index.checkAuthority(ctx); err != nil {
		return nil, err
	}
	return index, ctx.Err()
}

// A failed write invalidates the entire private destination. Check
// cancellation on each chunk even if both endpoints are regular files.
type projectSplitCompactWriter struct {
	ctx     context.Context
	out     io.Writer
	written int64
	buf     [metadataRecordChunkBytes]byte
}

func (w *projectSplitCompactWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > metadataLogicalFrameBytes-w.written {
		return 0, ErrMetadataWorkBudget
	}
	n, err := w.out.Write(p)
	w.written += int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (w *projectSplitCompactWriter) text(s string) error {
	_, err := io.WriteString(w, s)
	return err
}

func (w *projectSplitCompactWriter) copyPart(p legacySessionJSONPart) error {
	n, err := io.CopyBuffer(w, p.reader(), w.buf[:])
	if err == nil && n != p.size {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (w *projectSplitCompactWriter) header(index *projectSplitCompactIndex) error {
	sep := "{"
	for _, p := range index.ordinary {
		if p.role && index.display != nil {
			continue
		}
		if err := w.text(sep); err != nil {
			return err
		}
		sep = ","
		if err := w.copyPart(p.legacySessionJSONPart); err != nil {
			return err
		}
	}
	return nil
}

func (w *projectSplitCompactWriter) compact(index *projectSplitCompactIndex, m projectSplitCompactMarker) error {
	if index.display != nil {
		wire, err := index.display.encode(m)
		if err != nil {
			return err
		}
		if err := w.header(index); err != nil {
			return err
		}
		wire[0] = ','
		_, err = w.Write(wire)
		return err
	}
	if m.v2 {
		return errProjectSplitMismatch
	}
	wire, err := m.wire()
	if err != nil {
		return err
	}
	if err := w.header(index); err != nil {
		return err
	}
	return w.text(`,"` + projectSplitCompactKey + `":` + wire + "}")
}

// The caller still has to authorize these policy inputs before asking for
// any project. This validates their original wire representation before
// converting the parent. In particular a malformed team list must never
// decode as a project with unrestricted visibility.
func (index *projectSplitCompactIndex) checkAuthority(ctx context.Context) error {
	id := index.fields["id"]
	var buf [191*6 + 2]byte
	if id.size < 2 || id.size > int64(len(buf)) {
		return errProjectSplitMismatch
	}
	if _, err := id.input.ReadAt(buf[:id.size], id.start); err != nil {
		return err
	}
	if !projectSplitPairedEscapes(buf[:id.size]) {
		return errProjectSplitMismatch
	}
	teams := index.fields["teamIds"]
	if teams.size > int64(metadataWorkBytes()/32) {
		return ErrMetadataWorkBudget
	}
	s := legacySessionJSONScanner(ctx, teams)
	prefix, err := s.peek()
	if err != nil {
		return err
	}
	if prefix == 'n' {
		err = s.literal("null")
	} else {
		err = s.array(func(item metadataCollectionRange) error {
			if item.size < 2 || item.size > int64(len(buf)) {
				return errProjectSplitMismatch
			}
			raw := buf[:item.size]
			if _, err := teams.input.ReadAt(raw, item.offset); err != nil {
				return err
			}
			if raw[0] != '"' || !projectSplitPairedEscapes(raw) {
				return errProjectSplitMismatch
			}
			var key string
			if err := json.Unmarshal(raw, &key); err != nil || !validProjectChildID(key) {
				return errProjectSplitMismatch
			}
			return nil
		}, 0)
	}
	if err == nil {
		err = s.end()
	}
	if err != nil {
		return errors.Join(errProjectSplitMismatch, err)
	}
	return ctx.Err()
}
