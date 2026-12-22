package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// Only the physical v2 parent uses these display references. The two
// flags are independent: older projects can have either creator field.
type projectSplitDisplayRefs struct {
	leadID, creatorID   string
	creator, explicitID bool
}

type projectSplitDisplayWire struct {
	LeadID    string `json:"leadId,omitempty"`
	CreatorID string `json:"creatorId,omitempty"`
	Marker    string `json:"_flowProjectSplit"`
}

const (
	displayCreatorPointer byte = 1 << 6
	displayCreatorScalar  byte = 1 << 7
	displayFlags               = displayCreatorPointer | displayCreatorScalar
)

func (d projectSplitDisplayRefs) encode(m projectSplitCompactMarker) ([]byte, error) {
	if d.leadID != "" && !validProjectChildID(d.leadID) ||
		(d.creator || d.explicitID) != (d.creatorID != "") ||
		d.creatorID != "" && !validProjectChildID(d.creatorID) {
		return nil, errProjectSplitMismatch
	}
	m.v2, m.flags = true, 0
	if d.creator {
		m.flags |= displayCreatorPointer
	}
	if d.explicitID {
		m.flags |= displayCreatorScalar
	}
	wire, err := m.wire()
	if err != nil {
		return nil, err
	}
	return json.Marshal(projectSplitDisplayWire{d.leadID, d.creatorID, string(wire[1 : len(wire)-1])})
}

// Decode a canonical projection, never the entire parent. Comparing to
// the encoder also rejects duplicate, aliased or unrecognized members.
func decodeProjectSplitDisplay(raw []byte) (projectSplitDisplayRefs, projectSplitCompactMarker, error) {
	var empty projectSplitDisplayRefs
	var none projectSplitCompactMarker
	var w projectSplitDisplayWire
	if len(raw) > 4096 || !json.Valid(raw) || json.Unmarshal(raw, &w) != nil || len(w.Marker) != 45 || w.Marker[:3] != "v2:" {
		return empty, none, errProjectSplitMismatch
	}
	rawMarker := []byte(`"` + w.Marker + `"`)
	m, err := parseProjectSplitCompactMarker(legacySessionJSONPart{bytes.NewReader(rawMarker), 0, int64(len(rawMarker))})
	if err != nil {
		return empty, none, err
	}
	d := projectSplitDisplayRefs{w.LeadID, w.CreatorID, m.flags&displayCreatorPointer != 0, m.flags&displayCreatorScalar != 0}
	m.v2, m.flags = false, 0
	encoded, err := d.encode(m)
	if err != nil || !bytes.Equal(encoded, raw) {
		return empty, none, errProjectSplitMismatch
	}
	return d, m, nil
}

// Read only the original role spans. No user object may be silently
// dropped by a typed projection, including a duplicate or unknown field.
func readProjectSplitDisplay(ctx context.Context, owner *ResourceRead, index *projectSplitCompactIndex) (projectSplitDisplayRefs, map[string][]byte, error) {
	var refs projectSplitDisplayRefs
	original := make(map[string][]byte, 2)
	for _, name := range []string{"lead", "creator", "creatorId"} {
		part, ok := index.fields[name]
		if !ok {
			continue
		}
		if name == "creatorId" && part.size > 191*6+2 {
			return refs, nil, errProjectSplitMismatch
		}
		if part.size <= 0 || part.size > projectSplitBatchBytes {
			return refs, nil, ErrMetadataWorkBudget
		}
		raw, err := largeRowPartBytes(ctx, owner, part, 1)
		if err != nil {
			return refs, nil, err
		}
		if !json.Valid(raw) || !projectSplitPairedEscapes(raw) {
			return refs, nil, errProjectSplitMismatch
		}
		if name == "creatorId" {
			var id string
			if json.Unmarshal(raw, &id) != nil || !validProjectChildID(id) || refs.creator && refs.creatorID != id {
				return refs, nil, errProjectSplitMismatch
			}
			refs.creatorID, refs.explicitID = id, true
			continue
		}
		if raw[0] != '{' {
			return refs, nil, errProjectSplitMismatch
		}
		if err := projectSplitChildKeys(ctx, owner, raw, reflect.TypeFor[domain.User]()); err != nil {
			return refs, nil, err
		}
		fields, err := projectBackfillFields(ctx, part, "id")
		if err != nil {
			return refs, nil, err
		}
		id, err := projectBackfillID(fields["id"])
		if err != nil {
			return refs, nil, err
		}
		if !validProjectChildID(id) {
			return refs, nil, errProjectSplitMismatch
		}
		original[name] = raw
		if name == "lead" {
			refs.leadID = id
		} else {
			refs.creatorID, refs.creator = id, true
		}
	}
	return refs, original, ctx.Err()
}

// D3 selects the last occurrence for inline users. Multiple physical rows
// for one logical key, including SQLite byte aliases, have no stable owner.
// Keep only the two encoded values until the parent check is complete.
func (d projectSplitDisplayRefs) resolve(ctx context.Context, owner *ResourceRead, tx *sqlTx, workspace string) (map[string][]byte, error) {
	if owner == nil || owner.closed || owner.store == nil || tx == nil || tx.database != owner.store.db || !validProjectChildID(workspace) {
		return nil, ErrMetadataRecordQuery
	}
	if snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snap.database != nil &&
		(snap.database != tx.database || snap.reader != tx || snap.workspace != workspace) {
		return nil, ErrResourceAccessChanged
	}
	ids := make([]string, 0, 2)
	if d.leadID != "" {
		ids = append(ids, d.leadID)
	}
	if d.creator && d.creatorID != d.leadID {
		ids = append(ids, d.creatorID)
	}
	if len(ids) == 0 {
		return nil, ctx.Err()
	}
	slices.Sort(ids)
	byID := make(map[string][]byte, len(ids))
	accept := func(u domain.User) error {
		if !slices.Contains(ids, u.ID) || byID[u.ID] != nil || u.Deleted && !reflect.DeepEqual(u, domain.DeletedUserIdentity(u.ID)) {
			return errProjectSplitMismatch
		}
		cost, err := MetadataJSONEncodingWork(ctx, u)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, uint64(cost)+4096); err != nil {
			return err
		}
		data, err := json.Marshal(u)
		if err != nil {
			return err
		}
		byID[u.ID] = data
		return nil
	}
	inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "users")
	if err != nil {
		return nil, err
	}
	if inline {
		err = owner.inlineProjectPageUsers(ctx, tx, workspace, ids, accept)
	} else {
		err = owner.projectPageUsers(ctx, tx, workspace, ids, accept)
	}
	if err != nil {
		return nil, err
	}
	if len(byID) != len(ids) {
		return nil, errProjectSplitMismatch
	}
	return byID, nil
}

// This is a stricter test than comparing normalized D3 responses. A
// missing user would keep an embedded historical display in the old
// format, and a previous-value event may need the unrefreshed object.
func checkProjectSplitDisplay(ctx context.Context, tx *sqlTx, workspace string, index *projectSplitCompactIndex, marker projectSplitCompactMarker) error {
	if index.fields["lead"].input == nil && index.fields["creator"].input == nil && index.fields["creatorId"].input == nil {
		return ctx.Err()
	}
	if index.compact {
		return errProjectSplitMismatch
	}
	owner := &ResourceRead{store: tx.database.store}
	defer owner.Close()
	if err := owner.reserve(ctx, 256<<10); err != nil {
		return err
	}
	refs, original, err := readProjectSplitDisplay(ctx, owner, index)
	if err != nil {
		return err
	}
	wire, err := refs.encode(marker)
	if err != nil {
		return err
	}
	decoded, restored, err := decodeProjectSplitDisplay(wire)
	if err != nil {
		return err
	}
	if decoded != refs || restored != marker {
		return errProjectSplitMismatch
	}
	users, err := decoded.resolve(ctx, owner, tx, workspace)
	if err != nil {
		return err
	}
	for role, raw := range original {
		id := decoded.leadID
		if role == "creator" {
			id = decoded.creatorID
		}
		if err := projectSplitExactJSON(ctx, owner, raw, users[id]); err != nil {
			return err
		}
	}
	index.display = &refs
	return ctx.Err()
}
