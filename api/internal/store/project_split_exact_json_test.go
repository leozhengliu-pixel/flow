package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestProjectSplitExactJSON(t *testing.T) {
	owner := &ResourceRead{store: &SQLiteStore{}}
	defer owner.Close()
	for _, tc := range []struct {
		name, left, right string
		equal             bool
	}{
		{"order and escapes", ` {"a":[1,{"A":true,"a":null}], "b":"\ud83D\uDE03"} `, `{"b":"😃","\u0061":[1,{"a":null,"A":true}]}`, true},
		{"escaped slash", `"\\ud800"`, `"\u005cud800"`, true},
		{"real replacement character", `"\ufffd"`, `"�"`, true},
		{"nested numbers", `{"n":[1e99999,9007199254740993]}`, ` { "n": [ 1e99999, 9007199254740993 ] }`, true},
		{"unusual keys", `{"":1,"\u0000":"x"}`, `{"\u0000":"x","":1}`, true},
		{"nil", `null`, " null\n", true},
		{"empty", `[]`, `[]`, true},
		{"precision", `{"bodyData":{"n":9007199254740993}}`, `{"bodyData":{"n":9007199254740992}}`, false},
		{"exponent", `1e0`, `1E+0`, false},
		{"fraction", `1.0`, `1`, false},
		{"negative zero", `-0`, `0`, false},
		{"string", `"1"`, `1`, false},
		{"case", `{"id":"x"}`, `{"ID":"x"}`, false},
		{"missing null", `{"x":null}`, `{}`, false},
		{"missing array", `{"x":[]}`, `{}`, false},
		{"nil array", `null`, `[]`, false},
		{"empty object", `{}`, `[]`, false},
		{"order", `[1,2]`, `[2,1]`, false},
		{"repeated element", `[1,1]`, `[1]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := projectSplitExactJSON(t.Context(), owner, []byte(tc.left), []byte(tc.right))
			if tc.equal && err != nil || !tc.equal && !errors.Is(err, errProjectSplitMismatch) {
				t.Fatalf("want equal=%t, got %v", tc.equal, err)
			}
		})
	}
}

func TestProjectSplitExactJSONRejectsInvalid(t *testing.T) {
	owner := &ResourceRead{store: &SQLiteStore{}}
	defer owner.Close()
	for i, raw := range []string{
		"", `{}{}`, `{"x":1}x`, `[1,]`, `01`, `"\u123"`, "\"\xff\"", "{\"x\xff\":1}",
		`{"x":1,"x":1}`, `[{"x":1,"\u0078":2}]`, `{"😃":1,"\ud83d\ude03":2}`,
		`{"\ud800":null}`, `"\udfff"`, `"\ud800"`, `"\udfff\ud800"`, `"\ud800\u0041"`,
		`"\\\ud800"`, `"\ud800\\udc00"`, `"\ud800\ud800"`, `"\ud800\udc00\udc00"`,
	} {
		for _, pair := range [][2]string{{raw, raw}, {raw, `null`}, {`null`, raw}} {
			if err := projectSplitExactJSON(t.Context(), owner, []byte(pair[0]), []byte(pair[1])); !errors.Is(err, errProjectSplitMismatch) {
				t.Fatalf("invalid input %d: %v", i, err)
			}
		}
	}
}

func TestProjectSplitExactJSONBounds(t *testing.T) {
	budget := newMetadataWorkBudget(1 << 20)
	owner := &ResourceRead{store: &SQLiteStore{metadataResidency: &metadataResidency{work: budget}}}
	defer owner.Close()
	check := func(ctx context.Context, left, right []byte, want error) {
		t.Helper()
		err := projectSplitExactJSON(ctx, owner, left, right)
		if !errors.Is(err, want) || budget.used != 0 || budget.waiting != 0 {
			t.Fatalf("error=%v want=%v used=%d waiting=%d", err, want, budget.used, budget.waiting)
		}
	}
	ctx := t.Context()
	value := []byte(`{"v":1}`)
	check(ctx, value, []byte(`{ "v":1 }`), nil)
	check(ctx, value, []byte(`{"v":2}`), errProjectSplitMismatch)
	check(ctx, value, []byte(`{"v":1,"v":1}`), errProjectSplitMismatch)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	check(stopped, value, value, context.Canceled)
	oversize := make([]byte, projectSplitBatchBytes+1)
	check(ctx, value, oversize, ErrMetadataWorkBudget)
	check(ctx, oversize, value, ErrMetadataWorkBudget)
	nested := func(n int) []byte { return []byte(strings.Repeat("[", n) + "0" + strings.Repeat("]", n)) }
	ok := nested(metadataLogicalDepth)
	check(ctx, ok, ok, nil)
	deep := nested(metadataLogicalDepth + 1)
	check(ctx, deep, deep, ErrMetadataWorkBudget)
	// Neither array on its own exceeds the budget. Both decoded trees
	// must be admitted together before comparing nonidentical bytes.
	dense := []byte("[" + strings.Repeat("0,", 3000) + "1]")
	check(ctx, dense, append([]byte(" "), dense...), ErrMetadataWorkBudget)
	check(ctx, dense, dense, nil)
}
