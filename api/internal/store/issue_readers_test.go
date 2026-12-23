package store

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every write that hands its callback the former members also hands it the
// readers of an issue, or is named here with the reason why it cannot notify
// about one. Without the hook a notification reaches nobody.
func TestIssueWritersOfferIssueReaders(t *testing.T) {
	without := map[string]string{
		"bounded_record_mutation.go":  "one workspace record",
		"metadata_ordinal_profile.go": "order of workspace records",
		"project_small_write.go":      "project fields",
		"resident_project_write.go":   "project fields",
		"scoped_record_mutation.go":   "one workspace record",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := []string{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		former, readers := 0, 0
		for line := range strings.Lines(string(raw)) {
			target, value, assigned := strings.Cut(line, " = ")
			if !assigned || strings.HasPrefix(strings.TrimSpace(value), "nil") || strings.HasPrefix(strings.TrimSpace(value), "originalViewerRole") {
				continue
			}
			if strings.Contains(target, ".FormerMembers") {
				former++
			}
			if strings.Contains(target, ".IssueReaders") {
				readers++
			}
		}
		if former == 0 {
			continue
		}
		if _, exempt := without[file]; exempt {
			found = append(found, file)
			if readers != 0 {
				t.Errorf("%s offers the readers now: remove it from the exceptions", file)
			}
		} else if readers == 0 {
			t.Errorf("%s sets FormerMembers without IssueReaders", file)
		}
	}
	if len(found) != len(without) {
		t.Errorf("exceptions %v, found %v", without, slices.Sorted(slices.Values(found)))
	}
}
