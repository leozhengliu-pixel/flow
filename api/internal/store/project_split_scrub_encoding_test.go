package store

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitScrubEncoding(t *testing.T) {
	f := journalScaleDatabase(t)
	actor := domain.User{ID: "removed", Name: "Name", DisplayName: "Display", Email: "before@example.test"}
	anon := domain.DeletedUserIdentity(actor.ID)
	row := projectCommentRow{Comment: domain.Comment{ID: "id", User: actor, BodyData: map[string]any{"n": json.Number("9007199254740993")}}, PreviousID: "anchor"}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	row.User = anon
	want, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		input     []byte
		key       string
		canonical bool
	}{
		{"canonical", raw, "id", true},
		{"unknown", append([]byte(`{"extra":true,`), raw[1:]...), "id", false},
		{"duplicate", append([]byte(`{"id":"other",`), raw[1:]...), "id", false},
		{"wrong-key", raw, "other", false},
		{"trailing", append(bytes.Clone(raw), ' ', '1'), "id", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scrubbed, changed := ScrubPersonJSON(tc.input, anon, false)
			if !changed {
				t.Fatal("missing scrub")
			}
			expected := bytes.Clone(scrubbed)
			if tc.canonical {
				expected = want
			}
			got, err := f.scrubProjectEncoding(t.Context(), "workspace_content_records", []string{projectCommentKind, "project", tc.key}, tc.input, scrubbed)
			if err != nil || !bytes.Equal(got, expected) || bytes.Contains(got, []byte(actor.Email)) || !bytes.Contains(got, []byte("9007199254740993")) {
				t.Fatal("lost scrubbed value or number", err)
			}
		})
	}
}
