package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// The caller owns the scanned root until it has resolved the record ID
// and selected its inputs from the same snapshot.
type inlineRecordStream struct {
	root   *metadataInlineRoot
	fields []string
}

// Project only resident fields before decoding. A legal inline record collection
// can exceed a page without making the policy projection exceed a page.
func (s *SQLiteStore) readInlineResidentRoot(ctx context.Context, tx *sqlTx, workspace string, size int, legacyInlineTeams bool) ([]byte, map[string]string, error) {
	return s.readSelectedInlineRoot(ctx, tx, workspace, size, legacyInlineTeams, rootRecordSelection{})
}

func (s *SQLiteStore) readSelectedInlineRoot(ctx context.Context, tx *sqlTx, workspace string, size int, legacyInlineTeams bool, selection rootRecordSelection) ([]byte, map[string]string, error) {
	if s.maxStateBytes > 0 && size > s.maxStateBytes {
		return nil, nil, fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
	}
	// Includes the fixed parser buffers, retained projection, map decoding and
	// JSON's worst-case escaping while the existing validator filters it.
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 8<<20)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	read, err := s.scanMetadataInlineRoot(ctx, tx, workspace, int64(size))
	if err != nil {
		return nil, nil, err
	}
	if selection.stream != nil {
		selection.stream.root = read
	} else {
		defer read.Close()
	}
	root := map[string]json.RawMessage{}
	retained := int64(0)
	for name, part := range read.fields {
		mode := metadataResidencyFields()[name]
		if name == metadataCollectionsKey || mode == "core" || mode == "policy" || (selection.stream == nil && slices.Contains(selection.inline, name)) {
			if part.size > MetadataRecordPageMaxBytes-retained {
				return nil, nil, ErrMetadataPageBudget
			}
			retained += part.size
			raw := make([]byte, int(part.size))
			if _, err := read.source.ReadAt(raw, part.offset); err != nil {
				return nil, nil, err
			}
			root[name] = raw
			continue
		}
		// Record fields are omitted from resident policy. Preserve only the
		// shape test for other unsplit fields so coverage refusals stay exact.
		root[name] = json.RawMessage("null")
		if (mode != "records" || slices.Contains(selection.required, name)) && part.size > 2 {
			first := [1]byte{}
			if _, err := read.source.ReadAt(first[:], part.offset); err != nil {
				return nil, nil, err
			}
			if first[0] == '[' {
				root[name] = json.RawMessage("[0]")
			} else if first[0] == '{' {
				root[name] = json.RawMessage(`{"":0}`)
			}
		}
	}
	raw, err := json.Marshal(root)
	if err != nil {
		return nil, nil, err
	}
	projected, shapes, err := selectResidentRoot(raw, legacyInlineTeams, selection)
	if err == nil && selection.stream != nil {
		for _, name := range selection.inline {
			if shapes[name] == "" && read.fields[name].size > 2 {
				selection.stream.fields = append(selection.stream.fields, name)
			}
		}
	}
	return projected, shapes, err
}
