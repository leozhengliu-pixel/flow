package config

import "testing"

func TestListReadReviewSettings(t *testing.T) {
	for _, value := range []string{"true", "True", "TRUE"} {
		f := mustParse(t, "server:\n  listReads: {refuse: "+value+"}\n")
		if !f.Settings.listReads.Refuse {
			t.Errorf("refuse %s selected signal only", value)
		}
	}
	for _, value := range []string{"off", "nonsense", "0", "!!bool nonsense"} {
		if _, err := parse(t, "server:\n  listReads: {refuse: "+value+"}\n"); err == nil {
			t.Errorf("accepted refuse %s", value)
		}
	}
	for _, value := range []string{"{}", "{refuse: false}", "{refuse: False}", "{refuse: FALSE}", "null", "{refuse: null, signal: null, refusal: null, windowSeconds: null}"} {
		if f := mustParse(t, "server:\n  listReads: "+value+"\n"); f.Settings.listReads != defaultListReads || f.Settings.listReads.Refuse {
			t.Errorf("%s did not retain defaults", value)
		}
	}
}
