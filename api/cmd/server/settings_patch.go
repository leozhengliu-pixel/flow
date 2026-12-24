package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
)

// Normalize struct fields before choosing the writer. Map keys are user data.
func decodeSettingsPatch[T any](w http.ResponseWriter, r *http.Request, names ...string) (map[string]json.RawMessage, bool) {
	var raw map[string]json.RawMessage
	if !decodeJSON(w, r, &raw) {
		return nil, false
	}
	return settingsPatchKeys(w, reflect.TypeFor[T](), raw, names...)
}

func settingsPatchKeys(w http.ResponseWriter, typ reflect.Type, raw map[string]json.RawMessage, names ...string) (map[string]json.RawMessage, bool) {
	fields := make(map[string]reflect.Type, typ.NumField())
	for i := range typ.NumField() {
		field := typ.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		names = append(names, name)
		fields[name] = field.Type
	}
	patch := make(map[string]json.RawMessage, len(raw))
	for key, value := range raw {
		for _, name := range names {
			if strings.EqualFold(key, name) {
				key = name
				break
			}
		}
		if _, exists := patch[key]; exists {
			writeError(w, http.StatusBadRequest, errInvalid.Error())
			return nil, false
		}
		child := fields[key]
		if child != nil && child.Kind() == reflect.Pointer {
			child = child.Elem()
		}
		var nested map[string]json.RawMessage
		if child != nil && child.Kind() == reflect.Struct && json.Unmarshal(value, &nested) == nil && nested != nil {
			normalized, ok := settingsPatchKeys(w, child, nested)
			if !ok {
				return nil, false
			}
			value = jsonSnapshot(normalized)
		}
		patch[key] = value
	}
	return patch, true
}

// Merge objects recursively so independent preference updates do not reset
// unrelated fields. Arrays remain atomic selections rather than index patches.
func mergeSettingsPatch[T any](current T, patch map[string]json.RawMessage, protected ...string) (T, error) {
	for _, key := range protected {
		delete(patch, key)
	}
	encoded, err := json.Marshal(current)
	if err != nil {
		return current, err
	}
	merged, err := mergeSettingsObject(encoded, patch)
	if err != nil {
		return current, err
	}
	var result T
	decoder := json.NewDecoder(bytes.NewReader(merged))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return current, errInvalid
	}
	return result, nil
}

func mergeSettingsObject(current []byte, patch map[string]json.RawMessage) ([]byte, error) {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(current, &fields); err != nil {
		return nil, err
	}
	for key, value := range patch {
		value = bytes.TrimSpace(value)
		if bytes.Equal(value, []byte("null")) || len(value) == 0 {
			return nil, errInvalid
		}
		if value[0] == '{' {
			child := map[string]json.RawMessage{}
			if err := json.Unmarshal(value, &child); err != nil {
				return nil, errInvalid
			}
			base := fields[key]
			if len(base) == 0 || bytes.Equal(base, []byte("null")) {
				base = []byte("{}")
			}
			merged, err := mergeSettingsObject(base, child)
			if err != nil {
				return nil, err
			}
			fields[key] = merged
		} else {
			fields[key] = value
		}
	}
	return json.Marshal(fields)
}
