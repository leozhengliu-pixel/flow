package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProjectSplitIssueTriple(t *testing.T) {
	change := CommittedChange{TxID: "tx", AuthzEpoch: "gen:3", Invalidations: []string{}}
	for _, kind := range []string{"activities", "issue_field_history", "issues"} {
		change.Records = append(change.Records, RecordDelta{Key: RecordKey{Kind: kind, ID: `["a","b"]`}, Version: "2"})
	}
	input, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	check := func(raw []byte) bool {
		t.Helper()
		b := newMetadataHydrationBudget()
		before := b
		if !consumeIssueJournalTriple(&b, raw, "tx", "gen:3") {
			if b != before {
				t.Fatal("declined shortcut spent the fallback allowance")
			}
			return false
		}
		var decoded projectJournalEntry
		proof := projectChangeProof{latest: make(map[RecordKey]int64), before: &coldPublishState{}}
		if json.Unmarshal(raw, &decoded) != nil || decoded.TxID != "tx" || decoded.Seq != "" || decoded.AuthzEpoch != "gen:3" ||
			decoded.EventOnly || len(decoded.Invalidations) != 0 || len(decoded.Records) != 3 || !proof.acceptEntry(decoded) || len(proof.latest) != 0 {
			t.Fatalf("not equivalent to the original proof: %q", raw)
		}
		if before.bytes-b.bytes != len(raw) || before.work-b.work != journalChangeBaseWork+8*len(raw) {
			t.Fatal("wrong charge")
		}
		return true
	}
	if !check(input) || !check([]byte(strings.Replace(string(input), `"invalidations"`, `"eventOnly":false,"invalidations"`, 1))) {
		t.Fatal("unrecognized writer")
	}
	for _, edit := range [][2]string{
		{`"issues"`, `"projects"`}, {`"activities"`, `"project_comment"`}, {`"2"`, `"0"`},
		{`"tx"`, `"other"`}, {`"gen:3"`, `"gen:4"`}, {`"seq":""`, `"seq":"5"`},
		{`"invalidations":[]`, `"invalidations":["authz"]`},
		{`"issues"`, `"issues","Kind":"projects"`}, {`"issues"`, `"issues","Kind":"project_progress"`},
		{`"invalidations"`, `"eventOnly":true,"invalidations"`}, {`"version":"2"`, `"version":"9223372036854775808"`},
	} {
		if check([]byte(strings.Replace(string(input), edit[0], edit[1], 1))) {
			t.Fatalf("accepted %q", edit)
		}
	}
	for i := range input {
		if check(input[:i]) {
			t.Fatal("accepted a prefix")
		}
		for _, replacement := range []byte{0, '"', '\\', '[', ']', '}', ',', '0', 0xff} {
			changed := append([]byte(nil), input...)
			changed[i] = replacement
			check(changed)
		}
	}
	for _, k := range []string{"work", "bytes"} {
		b := newMetadataHydrationBudget()
		if k == "work" {
			b.work = journalChangeBaseWork + 8*len(input) - 1
		} else {
			b.bytes = len(input) - 1
		}
		before := b
		if consumeIssueJournalTriple(&b, input, "tx", "gen:3") || b != before {
			t.Fatal("accepted or charged an oversized change")
		}
	}
}
