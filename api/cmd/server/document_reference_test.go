package main

import (
	"net/http"
	"testing"
)

// Only the save of a title or a text says that the document does not exist.
func TestSaveOfAMissingDocument(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, _ := f.join(t, "Member", "member", f.public)
	for body, status := range map[string]int{
		`{"title":"Title"}`: http.StatusNotFound, `{"content":"Text"}`: http.StatusNotFound,
		`{"archived":true}`: http.StatusForbidden, `{"icon":"Document"}`: http.StatusForbidden, `{"teamIds":[]}`: http.StatusForbidden,
		`{"title":"Title","icon":"Document"}`: http.StatusForbidden,
	} {
		if w := f.serve(t.Context(), member, "", http.MethodPatch, "/api/documents/document_missing", body); w.Code != status {
			t.Errorf("%s: %d, want %d: %s", body, w.Code, status, w.Body)
		}
	}
}

func TestDocumentEditByPreviousSlug(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.document(t, map[string]any{"title": "Original", "teamIds": []string{f.public}})
	old := f.storedDocument(t, id).SlugID
	f.patch(t, "/api/documents/"+id, map[string]any{"title": "Renamed"})
	current := f.storedDocument(t, id).SlugID
	if old == "" || current == old {
		t.Fatal("expected a new slug")
	}
	for _, edit := range []struct {
		ref, body string
		want      int
	}{
		{old, `{"icon":"Document"}`, http.StatusForbidden},
		{current, `{"icon":"Document"}`, http.StatusOK},
		{old, `{"title":"Edited"}`, http.StatusOK},
	} {
		if w := f.serve(t.Context(), f.admin, "", http.MethodPatch, "/api/documents/"+edit.ref, edit.body); w.Code != edit.want {
			t.Errorf("%s %s: %d, want %d", edit.ref, edit.body, w.Code, edit.want)
		}
	}
}
