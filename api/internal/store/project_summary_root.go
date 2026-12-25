package store

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Restrict this optimization to small roots. Larger or ambiguous images
// keep the ordinary version check. Never borrow a second SQL connection.
const summaryRootLimit = 32 << 10

// Compare the entire serialized root except the value of its one top-level
// viewer. Keep unknown keys and their exact representation in the comparison.
func summaryRootViewer(raw []byte) (prefix, suffix []byte, id string, ok bool) {
	if len(raw) == 0 || len(raw) > summaryRootLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, valid := key.(string)
		if err != nil || !valid || seen[name] || len(seen) >= 512 {
			return
		}
		seen[name] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return
		}
		if strings.EqualFold(name, "viewer") && name != "viewer" {
			return
		}
		if name != "viewer" {
			continue
		}
		var validID bool
		id, validID = summaryViewerID(value)
		if !validID {
			return
		}
		end := d.InputOffset()
		prefix, suffix = raw[:end-int64(len(value))], raw[end:]
	}
	ok = id != ""
	return
}

// Require one unambiguous identity. encoding/json accepts aliases
// case-insensitively and would otherwise keep the last occurrence.
func summaryViewerID(raw []byte) (string, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return "", false
	}
	var id string
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || len(seen) >= 128 {
			return "", false
		}
		seen[name] = true
		if strings.EqualFold(name, "id") {
			if name != "id" || d.Decode(&id) != nil || id == "" {
				return "", false
			}
		} else {
			var ignored json.RawMessage
			if d.Decode(&ignored) != nil {
				return "", false
			}
		}
	}
	return id, id != ""
}
