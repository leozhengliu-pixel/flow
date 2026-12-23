package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// nestedRecordCheck is the validator recordJSONCheck replaced. It reads a value
// again for every level it is nested in, and admits and decodes each scalar. It
// stays as the reference for what a record may hold.
func nestedRecordCheck(p taskIssueJSON, part metadataCollectionRange, typ reflect.Type, depth int) error {
	if depth >= metadataLogicalDepth {
		return ErrMetadataWorkBudget
	}
	first, err := p.first(part)
	if err != nil {
		return err
	}
	if typ == reflect.TypeFor[json.RawMessage]() {
		return validateMetadataCollectionJSON(p.ctx, io.NewSectionReader(p.input, part.offset, part.size))
	}
	if typ == reflect.TypeFor[time.Time]() {
		_, err := teamTime(p.ctx, io.NewSectionReader(p.input, part.offset, part.size))
		return err
	}
	if typ.Kind() != reflect.Pointer && typ != reflect.TypeFor[domain.OptionalInt]() &&
		(typ.Implements(reflect.TypeFor[json.Unmarshaler]()) || reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]())) {
		return ErrBoundedMetadataCoverage
	}
	if first == 'n' {
		scanner := credentialScanner(p.ctx, p.input, part.offset, part.size)
		if err := scanner.spaces(); err != nil {
			return err
		}
		if err := scanner.literal("null"); err != nil {
			return err
		}
		return scanner.end()
	}
	if typ.Kind() == reflect.Pointer {
		return nestedRecordCheck(p, part, typ.Elem(), depth+1)
	}
	if typ == reflect.TypeFor[domain.OptionalInt]() {
		var value domain.OptionalInt
		return p.scalar(part, &value, false)
	}
	scanner := credentialScanner(p.ctx, p.input, part.offset, part.size)
	if err := scanner.spaces(); err != nil {
		return err
	}
	switch typ.Kind() {
	case reflect.String:
		_, err := VisitMetadataJSONStringChunks(p.ctx, io.NewSectionReader(p.input, part.offset, part.size), func([]byte) error { return nil })
		return err
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return p.scalar(part, reflect.New(typ).Interface(), false)
	case reflect.Struct:
		if first != '{' {
			return ErrMetadataRecordQuery
		}
		if err := scanner.object(func(key, value metadataCollectionRange) error {
			index, err := credentialField(p.input, key, typ)
			if err != nil || index < 0 {
				return err
			}
			field := typ.Field(index)
			if field.Anonymous || strings.Contains(field.Tag.Get("json"), ",string") {
				return ErrBoundedMetadataCoverage
			}
			return nestedRecordCheck(p, value, field.Type, depth+1)
		}, 0); err != nil {
			return err
		}
	case reflect.Slice, reflect.Array:
		if first != '[' {
			return ErrMetadataRecordQuery
		}
		if typ.Elem().Kind() == reflect.Uint8 {
			return ErrBoundedMetadataCoverage
		}
		index := 0
		if err := scanner.array(func(value metadataCollectionRange) error {
			index++
			if typ.Kind() == reflect.Array && index > typ.Len() {
				return nil
			}
			return nestedRecordCheck(p, value, typ.Elem(), depth+1)
		}, 0); err != nil {
			return err
		}
	case reflect.Map:
		if first != '{' {
			return ErrMetadataRecordQuery
		}
		if typ.Key().Kind() != reflect.String {
			return ErrBoundedMetadataCoverage
		}
		if err := scanner.object(func(_ metadataCollectionRange, value metadataCollectionRange) error {
			return nestedRecordCheck(p, value, typ.Elem(), depth+1)
		}, 0); err != nil {
			return err
		}
	case reflect.Interface:
		switch first {
		case '{':
			if err := scanner.object(func(_ metadataCollectionRange, value metadataCollectionRange) error {
				return nestedRecordCheck(p, value, typ, depth+1)
			}, 0); err != nil {
				return err
			}
		case '[':
			if err := scanner.array(func(value metadataCollectionRange) error { return nestedRecordCheck(p, value, typ, depth+1) }, 0); err != nil {
				return err
			}
		case '"':
			_, err := VisitMetadataJSONStringChunks(p.ctx, io.NewSectionReader(p.input, part.offset, part.size), func([]byte) error { return nil })
			return err
		default:
			var value any
			return p.scalar(part, &value, false)
		}
	default:
		return ErrBoundedMetadataCoverage
	}
	return scanner.end()
}

type recordCheckEmbedded struct {
	Inner int `json:"inner"`
}

type recordCheckKinds struct {
	recordCheckEmbedded `json:"embedded"`

	Text     string                `json:"text"`
	Flag     bool                  `json:"flag"`
	Int      int                   `json:"int"`
	Int8     int8                  `json:"int8"`
	Int16    int16                 `json:"int16"`
	Int32    int32                 `json:"int32"`
	Int64    int64                 `json:"int64"`
	Uint     uint                  `json:"uint"`
	Uint8    uint8                 `json:"uint8"`
	Uint16   uint16                `json:"uint16"`
	Uint32   uint32                `json:"uint32"`
	Uint64   uint64                `json:"uint64"`
	Float32  float32               `json:"float32"`
	Float64  float64               `json:"float64"`
	Pointer  **int                 `json:"pointer"`
	Optional domain.OptionalInt    `json:"optional"`
	At       time.Time             `json:"at"`
	AtRef    *time.Time            `json:"atRef"`
	Raw      json.RawMessage       `json:"raw"`
	Any      any                   `json:"any"`
	Values   map[string]any        `json:"values"`
	Counts   map[string]int8       `json:"counts"`
	Numbers  map[int]string        `json:"numbers"`
	List     []int16               `json:"list"`
	Pair     [2]int8               `json:"pair"`
	Bytes    []byte                `json:"bytes"`
	Child    *recordCheckKinds     `json:"child"`
	Children []recordCheckKinds    `json:"children"`
	Quoted   int                   `json:"quoted,string"`
	Decoder  recordCheckDecoder    `json:"decoder"`
	Decoders []*recordCheckDecoder `json:"decoders"`
	Channel  chan int              `json:"channel"`
	Fold     int                   `json:"FOLD"`
	Folded   string                `json:"fold"`
	Kelvin   bool                  `json:"kelvin"`
	Accent   bool                  `json:"é"`
	Untagged int
	Hidden   int `json:"-"`
}

type recordCheckDecoder struct{ Value int }

func (*recordCheckDecoder) UnmarshalJSON([]byte) error { return nil }

func recordCheckClass(err error) string {
	var typed *json.UnmarshalTypeError
	for name, target := range map[string]error{"budget": ErrMetadataWorkBudget, "query": ErrMetadataRecordQuery, "coverage": ErrBoundedMetadataCoverage, "string": ErrMetadataJSONString, "syntax": errMetadataCollectionJSON, "canceled": context.Canceled} {
		if errors.Is(err, target) {
			return name
		}
	}
	switch {
	case err == nil:
		return "accepted"
	case errors.As(err, &typed):
		return "type"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "end"
	}
	return "other"
}

// recordCheckCompare holds the check to its reference: both accept the record
// or neither does, and valid JSON is refused for the same reason. (A record
// with broken syntax after a value of the wrong type has two; the reference
// can meet the second one first.) The record lies inside a larger input.
func recordCheckCompare(t *testing.T, raw []byte, typ reflect.Type) bool {
	t.Helper()
	input := bytes.NewReader(append(append([]byte(`"`), raw...), `"]}`...))
	part := metadataCollectionRange{offset: 1, size: int64(len(raw))}
	owner := &ResourceRead{store: &SQLiteStore{}}
	defer owner.Close()
	parser := taskIssueJSON{ctx: t.Context(), input: input, owner: owner}
	want := recordCheckClass(nestedRecordCheck(parser, part, typ, 0))
	err := parser.validate(part, typ, 0)
	got := recordCheckClass(err)
	if (got == "accepted") != (want == "accepted") || json.Valid(raw) && got != want {
		t.Fatalf("%s: got %s (%v), want %s for %.300q", typ, got, err, want, raw)
	}
	return got == "accepted"
}

var recordCheckTokens = []string{
	`null`, `true`, `false`, `0`, `-0`, `1`, `-1`, `127`, `128`, `-128`, `-129`, `255`, `256`, `32767`, `32768`, `-32769`, `65535`, `65536`,
	`2147483647`, `2147483648`, `-2147483649`, `4294967295`, `4294967296`, `9223372036854775807`, `9223372036854775808`, `-9223372036854775808`, `-9223372036854775809`,
	`18446744073709551615`, `18446744073709551616`, `1.0`, `1.5`, `1e2`, `1E+2`, `1e-2`, `0.0`, `-0.0`, `3.4028235e38`, `3.4028236e38`, `3.5e38`, `1e39`, `1.7976931348623157e308`, `1.8e308`, `1e999`, `-1e999`, `1e-999`,
	`01`, `-`, `+1`, `1.`, `.5`, `1e`, `1e+`, `0x1`, `1_000`, `NaN`, `Infinity`, `nul`, `nulll`, `tru`, `truee`, `fals`, `True`,
	`""`, `"text"`, `"1"`, `"\u00e9\ud83d\ude00\ud800"`, "\"\xff\xc3\"", `"\x"`, `"\u12"`, `"\u12G4"`, "\"\x01\"", `"open`,
	`"2026-01-02T03:04:05Z"`, `"2026-01-02T03:04:05.123456789+01:00"`, `"2026-01-02T03:04:05,5Z"`, `"2026-01-02T3:04:05Z"`, `"2026-01-02T03:04:05+24:00"`, `"2026-02-30T03:04:05Z"`, `"2026-01-02"`, `"\u0032026-01-02T03:04:05Z"`,
	`{}`, `[]`, `[null]`, `[1]`, `[1,2]`, `[1,2,3]`, `[1,2,"x",{}]`, `[128]`, `[1,]`, `[,1]`, `[1 2]`, `[1`, `[`, `]`, `{"a":1}`, `{"a":128}`, `{"a":"x"}`, `{"1":"x"}`, `{"a":null}`, `{"a":1,}`, `{"a"}`, `{"a":}`, `{a:1}`, `{"a":1`, `{`, `}`, `{"a":1 "b":2}`,
	`{"text":"x","text":1}`, `{"text":1,"text":"x"}`, `{"any":[{"deep":[1,"x",null,true]}]}`, `{"value":1e999}`, `[[1e999]]`, `[{"int8":300}]`, `{"int8":300}`, `{"child":{"child":{"uint":-1}}}`,
	``, ` `, `,`, `:`, `/**/1`,
}

func TestRecordCheckTokensMatchReference(t *testing.T) {
	kinds := reflect.TypeFor[recordCheckKinds]()
	names := []string{"unknown", "EMBEDDED", "INT8", `int8`, "Fold", "FOLD", "Hidden", "-", "", "KELVIN", "\u212aelvin", "É", strings.Repeat("k", 200), strings.Repeat("k", 5000)}
	for index := range kinds.NumField() {
		name, _, _ := strings.Cut(kinds.Field(index).Tag.Get("json"), ",")
		names = append(names, name)
	}
	accepted := 0
	for _, token := range recordCheckTokens {
		for _, name := range names {
			for _, format := range []string{"{\"%s\":%s}", " \n{ \"%s\"\t: %s\r }  ", "{\"text\":\"x\",\"%s\":%s,\"flag\":true}"} {
				if recordCheckCompare(t, fmt.Appendf(nil, format, name, token), kinds) {
					accepted++
				}
			}
		}
		recordCheckCompare(t, []byte(token), kinds)
		recordCheckCompare(t, []byte(token), reflect.TypeFor[[]string]())
		recordCheckCompare(t, []byte(token), reflect.TypeFor[map[string]any]())
	}
	if accepted < 1000 {
		t.Fatalf("only %d records were accepted", accepted)
	}
}

func TestRecordCheckLimitsMatchReference(t *testing.T) {
	kinds := reflect.TypeFor[recordCheckKinds]()
	nested := func(name string, levels int, inner string) string {
		return `{"` + name + `":` + strings.Repeat("[", levels) + inner + strings.Repeat("]", levels) + `}`
	}
	accepted := 0
	check := func(raw string) {
		t.Helper()
		if recordCheckCompare(t, []byte(raw), kinds) {
			accepted++
		}
	}
	for _, levels := range []int{125, 126, 127, 128, 129, 300} {
		check(nested("any", levels, ""))
		check(nested("any", levels, "1"))
		check(nested("raw", levels, "1"))
		check(nested("unknown", levels, "1e999"))
		check(strings.Repeat(`{"child":`, levels) + `null` + strings.Repeat("}", levels))
	}
	for _, levels := range []int{9997, 9998, 9999, 10000, 10001} {
		check(nested("raw", levels, "1"))
		check(nested("unknown", levels, ""))
		check(`{"child":{"list":null,"unknown":` + strings.Repeat(`{"a":`, levels) + `1` + strings.Repeat("}", levels) + `}}`)
	}
	for _, digits := range []int{15, 19, 20, 127, 128, 129, 400, 20000} {
		for _, name := range []string{"int", "uint", "float64", "float32", "any", "optional", "raw", "unknown"} {
			check(`{"` + name + `":0.` + strings.Repeat("1", digits) + `}`)
			check(`{"` + name + `":` + strings.Repeat("0", digits) + `}`)
			check(`{"` + name + `":1` + strings.Repeat("0", digits) + `}`)
		}
	}
	for _, digits := range []int{1, 9, 10, 40, 100, 40000} {
		check(`{"at":"2026-01-02T03:04:05.` + strings.Repeat("7", digits) + `Z"}`)
		check(`{"atRef":"2026-01-02T03:04:05` + strings.Repeat("7", digits) + `Z"}`)
	}
	// A number too long for the work budget is refused, not decoded.
	check(`{"float64":1` + strings.Repeat("0", metadataWorkBytes()/16) + `}`)
	// Every token of a record meets the end of the read window.
	tail := `","text":"\u00e9\\","int8":-12,"flag":true,"float64":-1.25e-3,"at":"2026-01-02T03:04:05.123Z","any":{"a":[null,false]},"unknown":[{"b":"\""}],"optional":7}`
	for shift := range len(tail) + 8 {
		body := strings.Repeat("x", metadataRecordChunkBytes-shift)
		check(`{"unknown":"` + body + tail)
		check(`{"unknown":"` + body + strings.Replace(tail, "-12", "-129", 1))
		check(`{"unknown":"` + body + tail[:len(tail)-1])
	}
	if accepted < 200 {
		t.Fatalf("only %d records were accepted", accepted)
	}
}

func recordCheckRandom(random *rand.Rand, typ reflect.Type, depth int) string {
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	if depth > 6 || random.IntN(40) == 0 {
		return recordCheckTokens[random.IntN(len(recordCheckTokens))]
	}
	switch typ {
	case reflect.TypeFor[time.Time]():
		return pick(`"2026-01-02T03:04:05Z"`, `"2026-01-02T03:04:05.25+02:00"`, `null`)
	case reflect.TypeFor[json.RawMessage](), reflect.TypeFor[domain.OptionalInt]():
		return pick(`null`, `1`, `-3`)
	}
	switch typ.Kind() {
	case reflect.Pointer:
		if random.IntN(3) == 0 {
			return "null"
		}
		return recordCheckRandom(random, typ.Elem(), depth+1)
	case reflect.String:
		return pick(`""`, `"text"`, `"<b>\n\"é"`, `"`+strings.Repeat("long ", random.IntN(40))+`"`)
	case reflect.Bool:
		return pick(`true`, `false`)
	case reflect.Interface:
		return pick(`null`, `1.5`, `"x"`, `{"a":[1,{"b":null}]}`, `[true]`, `{}`)
	case reflect.Slice, reflect.Array:
		items := make([]string, random.IntN(4))
		for i := range items {
			items[i] = recordCheckRandom(random, typ.Elem(), depth+1)
		}
		return "[" + strings.Join(items, pick(",", " , ")) + "]"
	case reflect.Map:
		items := make([]string, random.IntN(3))
		for i := range items {
			items[i] = fmt.Sprintf("%q:%s", pick("a", "key", "1"), recordCheckRandom(random, typ.Elem(), depth+1))
		}
		return "{" + strings.Join(items, ",") + "}"
	case reflect.Struct:
		items := []string{}
		for range random.IntN(8) {
			field := typ.Field(random.IntN(typ.NumField()))
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			value := recordCheckRandom(random, field.Type, depth+1)
			switch random.IntN(12) {
			case 0:
				name = strings.ToUpper(name)
			case 1:
				name, value = "unknown", pick(`{"x":[1,2,{"y":1e999}]}`, `"s"`, `0`)
			}
			items = append(items, `"`+name+`":`+value)
		}
		return "{" + strings.Join(items, pick(",", "\n,\t")) + "}"
	}
	return pick(`0`, `1`, `-1`, `100`, `70000`, `1.25`, `1e3`)
}

func TestRecordCheckGeneratedMatchesReference(t *testing.T) {
	random := rand.New(rand.NewPCG(20261221, 7))
	const damage = "{}[]\",:\\0123456789-+.eEtrufalsn \n\x00\xff"
	accepted, rejected := 0, 0
	for _, typ := range []reflect.Type{reflect.TypeFor[recordCheckKinds](), reflect.TypeFor[domain.Project](), reflect.TypeFor[domain.Issue](), reflect.TypeFor[domain.Document](), reflect.TypeFor[domain.Initiative]()} {
		for range 4000 {
			raw := []byte(recordCheckRandom(random, typ, 0))
			for range 3 {
				if recordCheckCompare(t, raw, typ) {
					accepted++
				} else {
					rejected++
				}
				if len(raw) == 0 {
					break
				}
				switch at := random.IntN(len(raw)); random.IntN(3) {
				case 0:
					raw[at] = damage[random.IntN(len(damage))]
				case 1:
					raw = append(raw[:at], raw[at+1:]...)
				default:
					raw = raw[:at]
				}
			}
		}
	}
	t.Logf("%d accepted, %d rejected", accepted, rejected)
	if accepted < 5000 || rejected < 5000 {
		t.Fatal("the generated records exercise only one side")
	}
}

// The fields located by the check project to what reading the record again
// gives, whichever occurrences and names they have.
func TestRecordCheckLocatesProjectedFields(t *testing.T) {
	typ := reflect.TypeFor[domain.Project]()
	random := rand.New(rand.NewPCG(20261221, 8))
	records := []string{
		`null`, `{}`, `{"id":"one","id":null,"ID":"two"}`, `{"teamIds":["a","b"],"teamIds":["c"]}`,
		`{"status":{"id":"a","name":"b"},"status":{"name":"c"},"lead":{"id":"u"},"lead":null}`,
		`{"id":"one"` + strings.Repeat(`,"name":"later"`, recordJSONSpans) + `,"summary":"last"}`,
	}
	for len(records) < 3000 {
		records = append(records, recordCheckRandom(random, typ, 0))
	}
	compared := 0
	for _, raw := range records {
		owner := &ResourceRead{store: &SQLiteStore{}}
		part := metadataCollectionRange{size: int64(len(raw))}
		parser := taskIssueJSON{ctx: t.Context(), input: strings.NewReader(raw), owner: owner, fields: projectDirectoryJSONFields(append([]string{"Milestones"}, projectDirectoryListFields...), true)}
		spans, err := parser.validateFields(part, typ, 0, true)
		if err != nil {
			continue
		}
		var want, got domain.Project
		wantErr := parser.project(part, reflect.ValueOf(&want).Elem(), 0)
		err = parser.projectFields(part, spans, reflect.ValueOf(&got).Elem())
		if (err == nil) != (wantErr == nil) || !reflect.DeepEqual(got, want) {
			t.Fatalf("projected %+v (%v), want %+v (%v) for %s", got, err, want, wantErr, raw)
		}
		compared++
		owner.Close()
	}
	if compared < 1000 {
		t.Fatalf("only %d records were projected", compared)
	}
}

func recordCheckHistory(t *testing.T, points int) []byte {
	t.Helper()
	project := domain.Project{ID: "history", Name: "History"}
	for i := range points {
		project.ProgressHistory = append(project.ProgressHistory, domain.ProjectProgressHistoryPoint{Date: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC), Value: float64(i) / 4, ScopeEstimate: float64(i), ScopeCount: i})
	}
	raw, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A record is admitted once, and read once, however many numbers it holds.
func TestRecordCheckAdmitsRecordOnce(t *testing.T) {
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": {}})
	typ := reflect.TypeFor[domain.Project]()
	for _, points := range []int{1, 2000} {
		raw := recordCheckHistory(t, points)
		input := &recordCheckReads{ReaderAt: bytes.NewReader(raw)}
		ctx := &aggregateReadCounter{Context: t.Context()}
		owner := &ResourceRead{store: view}
		parser := taskIssueJSON{ctx: ctx, input: input, owner: owner}
		part := metadataCollectionRange{size: int64(len(raw))}
		if err := parser.validate(part, typ, 0); err != nil {
			t.Fatal(err)
		}
		if ctx.leases.Load() != 1 || input.bytes != part.size {
			t.Fatalf("%d points: %d admissions and %d bytes read for a record of %d", points, ctx.leases.Load(), input.bytes, part.size)
		}
		restore := view.SetMetadataWorkLimitForTesting(16 << 10)
		err := parser.validate(part, typ, 0)
		restore()
		if !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatalf("a check without room for its window returned %v", err)
		}
		canceling, cancel := context.WithCancel(t.Context())
		parser.ctx = &aggregatePublicationCancelContext{Context: canceling, cancel: cancel, at: 4}
		if err := parser.validate(part, typ, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("a check canceled while reading returned %v", err)
		}
		cancel()
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("the check retained %d bytes of work", used)
		}
	}
}

type recordCheckReads struct {
	io.ReaderAt
	bytes int64
}

func (r *recordCheckReads) ReadAt(p []byte, offset int64) (int, error) {
	count, err := r.ReaderAt.ReadAt(p, offset)
	r.bytes += int64(count)
	return count, err
}

func BenchmarkRecordCheck(b *testing.B) {
	project := domain.Project{ID: "history", Name: "History", Description: strings.Repeat("Body text. ", 200)}
	for i := range 300 {
		point := domain.ProjectProgressHistoryPoint{Date: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC), Value: float64(i) / 4, ScopeEstimate: float64(i), ScopeCount: i}
		project.ProgressHistory, project.ScopeHistory = append(project.ProgressHistory, point), append(project.ScopeHistory, point)
	}
	raw, err := json.Marshal(project)
	if err != nil {
		b.Fatal(err)
	}
	owner := &ResourceRead{store: &SQLiteStore{metadataResidency: newMetadataResidency()}}
	defer owner.Close()
	parser := taskIssueJSON{ctx: b.Context(), input: bytes.NewReader(raw), owner: owner}
	part := metadataCollectionRange{size: int64(len(raw))}
	for _, check := range []struct {
		name string
		run  func() error
	}{
		{"single-pass", func() error { return parser.validate(part, reflect.TypeFor[domain.Project](), 0) }},
		{"nested", func() error { return nestedRecordCheck(parser, part, reflect.TypeFor[domain.Project](), 0) }},
	} {
		b.Run(check.name, func(b *testing.B) {
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				if err := check.run(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
