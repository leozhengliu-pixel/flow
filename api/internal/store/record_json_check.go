package store

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
)

// recordJSONNesting is encoding/json's limit on open objects and arrays.
const recordJSONNesting = 10000

// recordJSONSpans bounds the fields a check remembers for projection.
const recordJSONSpans = 128

// recordJSONWork covers what checking one record holds besides its read
// window: a byte for each open container, the spans and the scalar being
// parsed.
const recordJSONWork = 16 << 10

// recordJSONScalar is the longest number or time checked in the window. The
// window then holds it and the byte after it.
const (
	recordJSONScalar = 128
	recordJSONAhead  = recordJSONScalar + 1
)

// recordJSONSpan is one occurrence of a known field of the record.
type recordJSONSpan struct {
	field int
	value metadataCollectionRange
}

type recordJSONKind uint8

const (
	recordJSONUnsupported recordJSONKind = iota
	recordJSONRaw
	recordJSONTime
	recordJSONPointer
	recordJSONOptionalInt
	recordJSONString
	recordJSONBool
	recordJSONInt
	recordJSONUint
	recordJSONFloat
	recordJSONStruct
	recordJSONList
	recordJSONMap
	recordJSONAny
)

// recordJSONPlan is a Go type reduced to what checking a value needs, so
// that a record's repeated values do not reflect on their type again.
type recordJSONPlan struct {
	kind recordJSONKind
	typ  reflect.Type
	bits int
	// An array ignores the elements after its length; a slice has no limit.
	limit int
	// A list of bytes or a map with other keys than strings may only be
	// null. A type with its own JSON decoder is refused even then.
	unsupported bool
	elem        *recordJSONPlan
	fields      []*recordJSONPlan // nil for an embedded or quoted field
	names       map[string]int
}

var recordJSONPlans sync.Map // reflect.Type -> *recordJSONPlan

func recordJSONPlanOf(typ reflect.Type) *recordJSONPlan {
	if plan, ok := recordJSONPlans.Load(typ); ok {
		return plan.(*recordJSONPlan)
	}
	plan, _ := recordJSONPlans.LoadOrStore(typ, newRecordJSONPlan(typ, map[reflect.Type]*recordJSONPlan{}))
	return plan.(*recordJSONPlan)
}

func newRecordJSONPlan(typ reflect.Type, known map[reflect.Type]*recordJSONPlan) *recordJSONPlan {
	if plan := known[typ]; plan != nil {
		return plan
	}
	plan := &recordJSONPlan{typ: typ}
	known[typ] = plan
	unmarshaler := reflect.TypeFor[json.Unmarshaler]()
	switch {
	case typ == reflect.TypeFor[json.RawMessage]():
		plan.kind = recordJSONRaw
		return plan
	case typ == reflect.TypeFor[time.Time]():
		plan.kind = recordJSONTime
		return plan
	case typ == reflect.TypeFor[domain.OptionalInt]():
		plan.kind, plan.bits = recordJSONOptionalInt, strconv.IntSize
		return plan
	case typ.Kind() != reflect.Pointer && (typ.Implements(unmarshaler) || reflect.PointerTo(typ).Implements(unmarshaler)):
		plan.unsupported = true
		return plan
	}
	switch typ.Kind() {
	case reflect.Pointer:
		plan.kind, plan.elem = recordJSONPointer, newRecordJSONPlan(typ.Elem(), known)
	case reflect.String:
		plan.kind = recordJSONString
	case reflect.Bool:
		plan.kind = recordJSONBool
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		plan.kind, plan.bits = recordJSONInt, typ.Bits()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		plan.kind, plan.bits = recordJSONUint, typ.Bits()
	case reflect.Float32, reflect.Float64:
		plan.kind, plan.bits = recordJSONFloat, typ.Bits()
	case reflect.Interface:
		plan.kind, plan.bits, plan.elem = recordJSONAny, 64, plan
	case reflect.Slice, reflect.Array:
		plan.kind, plan.limit = recordJSONList, -1
		if typ.Kind() == reflect.Array {
			plan.limit = typ.Len()
		}
		if plan.unsupported = typ.Elem().Kind() == reflect.Uint8; !plan.unsupported {
			plan.elem = newRecordJSONPlan(typ.Elem(), known)
		}
	case reflect.Map:
		plan.kind = recordJSONMap
		if plan.unsupported = typ.Key().Kind() != reflect.String; !plan.unsupported {
			plan.elem = newRecordJSONPlan(typ.Elem(), known)
		}
	case reflect.Struct:
		plan.kind = recordJSONStruct
		plan.fields = make([]*recordJSONPlan, typ.NumField())
		plan.names = map[string]int{}
		tags := credentialFieldTags(typ)
		for _, tag := range tags {
			field := typ.Field(tag.index)
			if !field.Anonymous && !strings.Contains(field.Tag.Get("json"), ",string") {
				plan.fields[tag.index] = newRecordJSONPlan(field.Type, known)
			}
			// Field order decides between names that differ only in case, as
			// in credentialField.
			for _, first := range tags {
				if strings.EqualFold(first.name, tag.name) {
					plan.names[tag.name] = first.index
					break
				}
			}
		}
	}
	return plan
}

// recordJSONCheck reads a record once, from start to end. Every value is
// checked against its type where it is read: nothing is decoded, retained or
// admitted per value, and a history of thousands of numbers costs one pass
// over its bytes. Cancellation is observed at every window.
type recordJSONCheck struct {
	record taskIssueJSON
	buffer []byte
	window []byte
	base   int64 // the record offset of window[0]
	next   int
	end    int64
	open   []byte // the closing byte of every container of a skipped value
	spans  []recordJSONSpan
	// more reports that the record holds more fields than spans remembers.
	more bool
}

// validate checks every known field of a record (an object, an array or
// null), even one a later occurrence overwrites. Unknown fields keep
// encoding/json's syntax-only validation.
func (p taskIssueJSON) validate(part metadataCollectionRange, typ reflect.Type, depth int) error {
	_, err := p.validateFields(part, typ, depth, false)
	return err
}

// validateFields also returns where the record's own fields are, so that a
// projection need not read the record again. It returns none for a record
// with more of them than recordJSONSpans.
func (p taskIssueJSON) validateFields(part metadataCollectionRange, typ reflect.Type, depth int, locate bool) ([]recordJSONSpan, error) {
	if zzNested != nil {
		return nil, zzNested(p, part, typ, depth)
	}
	size := int(min(max(part.size, 16), metadataRecordChunkBytes))
	_, release, err := p.owner.store.tryAdmitAdditionalMetadataWork(p.ctx, size+recordJSONWork)
	if err != nil {
		return nil, err
	}
	defer release()
	c := &recordJSONCheck{record: p, buffer: make([]byte, size), base: part.offset, end: part.offset + part.size}
	if locate {
		c.spans = make([]recordJSONSpan, 0, recordJSONSpans)
	}
	if err := c.value(recordJSONPlanOf(typ), depth, 0); err != nil {
		return nil, err
	}
	if err := c.finish(); err != nil {
		return nil, err
	}
	if c.more {
		return nil, nil
	}
	return c.spans, nil
}

func (c *recordJSONCheck) offset() int64 { return c.base + int64(c.next) }

// fill replaces a consumed window. It reports false at the record's end.
func (c *recordJSONCheck) fill() (bool, error) {
	if c.next < len(c.window) {
		return true, nil
	}
	if err := c.record.ctx.Err(); err != nil {
		return false, err
	}
	c.base, c.next = c.offset(), 0
	c.window = c.buffer[:0]
	size := min(int64(len(c.buffer)), c.end-c.base)
	if size <= 0 {
		return false, nil
	}
	count, err := c.record.input.ReadAt(c.buffer[:size], c.base)
	if count == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return false, err
	}
	c.window = c.buffer[:count]
	return true, nil
}

// ahead moves the window forward if it ends within the next few bytes, so
// that a field name, number or time is read whole.
func (c *recordJSONCheck) ahead() error {
	rest := len(c.window) - c.next
	left := c.end - c.offset() - int64(rest)
	if rest >= recordJSONAhead || left <= 0 {
		return nil
	}
	if err := c.record.ctx.Err(); err != nil {
		return err
	}
	copy(c.buffer, c.window[c.next:])
	c.base, c.next = c.offset(), 0
	count, err := c.record.input.ReadAt(c.buffer[rest:rest+int(min(int64(len(c.buffer)-rest), left))], c.base+int64(rest))
	c.window = c.buffer[:rest+count]
	if count == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

func (c *recordJSONCheck) peek() (byte, error) {
	if c.next == len(c.window) {
		if ok, err := c.fill(); err != nil {
			return 0, err
		} else if !ok {
			return 0, io.ErrUnexpectedEOF
		}
	}
	return c.window[c.next], nil
}

func (c *recordJSONCheck) read() (byte, error) {
	b, err := c.peek()
	if err == nil {
		c.next++
	}
	return b, err
}

func (c *recordJSONCheck) expect(want byte) error {
	b, err := c.read()
	if err == nil && b != want {
		err = errMetadataCollectionJSON
	}
	return err
}

func (c *recordJSONCheck) literal(value string) error {
	for i := range value {
		if err := c.expect(value[i]); err != nil {
			return err
		}
	}
	return nil
}

func (c *recordJSONCheck) spaces() error {
	for {
		for c.next < len(c.window) {
			if b := c.window[c.next]; b != ' ' && b != '\t' && b != '\r' && b != '\n' {
				return nil
			}
			c.next++
		}
		if ok, err := c.fill(); err != nil || !ok {
			return err
		}
	}
}

// token skips spaces and returns the next byte without consuming it.
func (c *recordJSONCheck) token() (byte, error) {
	if err := c.spaces(); err != nil {
		return 0, err
	}
	return c.peek()
}

func (c *recordJSONCheck) finish() error {
	if err := c.spaces(); err != nil {
		return err
	}
	if c.offset() != c.end {
		return errMetadataCollectionJSON
	}
	return c.record.ctx.Err()
}

func (c *recordJSONCheck) string() error {
	if err := c.expect('"'); err != nil {
		return err
	}
	for {
		c.next += metadataCollectionStringRun(c.window[c.next:])
		b, err := c.read()
		if err != nil {
			return err
		}
		switch {
		case b == '"':
			return nil
		case b < 0x20:
			return errMetadataCollectionJSON
		case b != '\\':
			continue
		}
		// An invalid escape, or one the window cuts.
		if b, err = c.read(); err != nil {
			return err
		}
		switch b {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			for range 4 {
				if b, err = c.read(); err != nil {
					return err
				}
				if !(b >= '0' && b <= '9' || b >= 'A' && b <= 'F' || b >= 'a' && b <= 'f') {
					return errMetadataCollectionJSON
				}
			}
		default:
			return errMetadataCollectionJSON
		}
	}
}

// digits consumes at least one digit.
func (c *recordJSONCheck) digits() error {
	if b, err := c.read(); err != nil {
		return err
	} else if b < '0' || b > '9' {
		return errMetadataCollectionJSON
	}
	for {
		for c.next < len(c.window) {
			if b := c.window[c.next]; b < '0' || b > '9' {
				return nil
			}
			c.next++
		}
		if ok, err := c.fill(); err != nil || !ok {
			return err
		}
	}
}

// follows consumes the next byte if it is one of the two.
func (c *recordJSONCheck) follows(one, other byte) (bool, error) {
	if ok, err := c.fill(); err != nil || !ok {
		return false, err
	}
	if b := c.window[c.next]; b != one && b != other {
		return false, nil
	}
	c.next++
	return true, nil
}

func (c *recordJSONCheck) number() error {
	if _, err := c.follows('-', '-'); err != nil {
		return err
	}
	if zero, err := c.follows('0', '0'); err != nil {
		return err
	} else if !zero {
		if err := c.digits(); err != nil {
			return err
		}
	}
	if fraction, err := c.follows('.', '.'); err != nil {
		return err
	} else if fraction {
		if err := c.digits(); err != nil {
			return err
		}
	}
	if exponent, err := c.follows('e', 'E'); err != nil {
		return err
	} else if exponent {
		if _, err := c.follows('+', '-'); err != nil {
			return err
		}
		return c.digits()
	}
	return nil
}

// skip checks only the syntax of the next value, inside open containers. It
// keeps one byte for each container it opens instead of recursing.
func (c *recordJSONCheck) skip(open int) error {
	c.open = c.open[:0]
	for {
		b, err := c.token()
		if err != nil {
			return err
		}
		switch b {
		case '{', '[':
			if open+len(c.open) >= recordJSONNesting {
				return errMetadataCollectionJSON
			}
			c.next++
			closing := b + 2 // '}' and ']' follow their opening byte by two.
			if b, err = c.token(); err != nil {
				return err
			}
			if b == closing {
				c.next++
				break
			}
			c.open = append(c.open, closing)
			if closing == '}' {
				if err := c.name(); err != nil {
					return err
				}
			}
			continue
		case '"':
			err = c.string()
		case 'n':
			err = c.literal("null")
		case 't':
			err = c.literal("true")
		case 'f':
			err = c.literal("false")
		default:
			err = c.number()
		}
		if err != nil {
			return err
		}
		for {
			if len(c.open) == 0 {
				return nil
			}
			closing := c.open[len(c.open)-1]
			more, err := c.follow(closing)
			if err != nil {
				return err
			}
			if !more {
				c.open = c.open[:len(c.open)-1]
				continue
			}
			if closing == '}' {
				if err := c.name(); err != nil {
					return err
				}
			}
			break
		}
	}
}

// follow consumes the comma before another value, or the container's end.
func (c *recordJSONCheck) follow(closing byte) (bool, error) {
	b, err := c.token()
	if err != nil {
		return false, err
	}
	c.next++
	if b != ',' && b != closing {
		return false, errMetadataCollectionJSON
	}
	return b == ',', nil
}

// name consumes an object key and its colon.
func (c *recordJSONCheck) name() error {
	if err := c.spaces(); err != nil {
		return err
	}
	if err := c.string(); err != nil {
		return err
	}
	return c.colon()
}

func (c *recordJSONCheck) colon() error {
	if err := c.spaces(); err != nil {
		return err
	}
	return c.expect(':')
}

// field consumes a key of plan's struct and its colon, and returns the field
// it names, or -1.
func (c *recordJSONCheck) field(plan *recordJSONPlan) (int, error) {
	if b, err := c.token(); err != nil {
		return -1, err
	} else if b != '"' {
		return -1, errMetadataCollectionJSON
	}
	if err := c.ahead(); err != nil {
		return -1, err
	}
	raw := c.window[c.next+1:]
	raw = raw[:min(len(raw), credentialPlainKeyBytes)]
	for i, b := range raw {
		if b == '"' {
			// A name spelled as its field needs no comparison with the others.
			if index, ok := plan.names[string(raw[:i])]; ok {
				c.next += i + 2
				return index, c.colon()
			}
			break
		}
		if b < 0x20 || b > 0x7e || b == '\\' {
			break
		}
	}
	start := c.offset()
	if err := c.string(); err != nil {
		return -1, err
	}
	index, err := credentialField(c.record.input, metadataCollectionRange{start, c.offset() - start}, plan.typ)
	if err != nil {
		return -1, err
	}
	return index, c.colon()
}

// value checks the next value against plan, inside open containers and depth
// typed values.
func (c *recordJSONCheck) value(plan *recordJSONPlan, depth, open int) error {
	if depth >= metadataLogicalDepth {
		return ErrMetadataWorkBudget
	}
	b, err := c.token()
	if err != nil {
		return err
	}
	switch plan.kind {
	case recordJSONRaw:
		return c.skip(open)
	case recordJSONUnsupported:
		if b == 'n' && !plan.unsupported {
			return c.literal("null")
		}
		return ErrBoundedMetadataCoverage
	}
	if b == 'n' {
		return c.literal("null")
	}
	switch plan.kind {
	case recordJSONTime:
		return c.time(b, open)
	case recordJSONPointer:
		return c.value(plan.elem, depth+1, open)
	case recordJSONString:
		if b != '"' {
			return ErrMetadataJSONString
		}
		return c.string()
	case recordJSONStruct, recordJSONMap:
		if b != '{' {
			return ErrMetadataRecordQuery
		}
		return c.object(plan, depth, open+1)
	case recordJSONList:
		if b != '[' {
			return ErrMetadataRecordQuery
		}
		return c.list(plan, depth, open+1)
	case recordJSONAny:
		switch b {
		case '{':
			return c.object(plan, depth, open+1)
		case '[':
			return c.list(plan, depth, open+1)
		case '"':
			return c.string()
		}
	}
	return c.scalar(plan, b, open)
}

func (c *recordJSONCheck) object(plan *recordJSONPlan, depth, open int) error {
	if plan.unsupported {
		return ErrBoundedMetadataCoverage
	}
	c.next++
	if b, err := c.token(); err != nil {
		return err
	} else if b == '}' {
		c.next++
		return nil
	}
	for more := true; more; {
		index, elem := -1, plan.elem
		var err error
		if plan.kind == recordJSONStruct {
			if index, err = c.field(plan); err != nil {
				return err
			}
			if index >= 0 {
				if elem = plan.fields[index]; elem == nil {
					return ErrBoundedMetadataCoverage
				}
			}
		} else if err = c.name(); err != nil {
			return err
		}
		if err = c.spaces(); err != nil {
			return err
		}
		start := c.offset()
		if elem == nil {
			err = c.skip(open)
		} else {
			err = c.value(elem, depth+1, open)
		}
		if err != nil {
			return err
		}
		if open == 1 && index >= 0 && c.spans != nil && !c.more {
			if c.more = len(c.spans) == cap(c.spans); !c.more {
				c.spans = append(c.spans, recordJSONSpan{index, metadataCollectionRange{start, c.offset() - start}})
			}
		}
		if more, err = c.follow('}'); err != nil {
			return err
		}
	}
	return nil
}

func (c *recordJSONCheck) list(plan *recordJSONPlan, depth, open int) error {
	if plan.unsupported {
		return ErrBoundedMetadataCoverage
	}
	c.next++
	if b, err := c.token(); err != nil {
		return err
	} else if b == ']' {
		c.next++
		return nil
	}
	count := 0
	for more := true; more; {
		var err error
		if count++; plan.kind == recordJSONList && plan.limit >= 0 && count > plan.limit {
			err = c.skip(open)
		} else {
			err = c.value(plan.elem, depth+1, open)
		}
		if err != nil {
			return err
		}
		if more, err = c.follow(']'); err != nil {
			return err
		}
	}
	return nil
}

// scalar accepts the numbers and booleans it can prove encoding/json decodes
// into the type. The decoder itself judges every other token.
func (c *recordJSONCheck) scalar(plan *recordJSONPlan, first byte, open int) error {
	if err := c.ahead(); err != nil {
		return err
	}
	start, base, from := c.offset(), c.base, c.next
	switch {
	case first == 't' || first == 'f':
		value := "true"
		if first == 'f' {
			value = "false"
		}
		if err := c.literal(value); err != nil {
			return err
		}
		if plan.kind == recordJSONBool || plan.kind == recordJSONAny {
			return nil
		}
	case first == '"' || first == '{' || first == '[':
		if err := c.skip(open); err != nil {
			return err
		}
	default:
		if err := c.number(); err != nil {
			return err
		}
		if c.base == base && c.next-from <= recordJSONScalar && plan.fits(c.window[from:c.next]) {
			return nil
		}
	}
	target := any(new(any))
	if plan.kind != recordJSONAny {
		target = reflect.New(plan.typ).Interface()
	}
	return c.record.scalar(metadataCollectionRange{start, c.offset() - start}, target, false)
}

// fits reports whether a valid JSON number is in the type's range.
func (p *recordJSONPlan) fits(raw []byte) bool {
	switch p.kind {
	case recordJSONInt, recordJSONOptionalInt:
		_, err := strconv.ParseInt(string(raw), 10, p.bits)
		return err == nil
	case recordJSONUint:
		_, err := strconv.ParseUint(string(raw), 10, p.bits)
		return err == nil
	case recordJSONFloat, recordJSONAny:
		_, err := strconv.ParseFloat(string(raw), p.bits)
		return err == nil
	}
	return false
}

func (c *recordJSONCheck) time(first byte, open int) error {
	if err := c.ahead(); err != nil {
		return err
	}
	start, base, from := c.offset(), c.base, c.next
	if first != '"' {
		if err := c.skip(open); err != nil {
			return err
		}
	} else {
		if err := c.string(); err != nil {
			return err
		}
		if c.base == base && c.next-from <= recordJSONScalar {
			var value time.Time
			if value.UnmarshalJSON(c.window[from:c.next]) == nil {
				return nil
			}
		}
	}
	// Fractions of any length are valid; teamTime reads them without
	// retaining them.
	_, err := teamTime(c.record.ctx, io.NewSectionReader(c.record.input, start, c.offset()-start))
	return err
}

// projectFields is project for a checked record: it reads only the selected
// ones of the fields validateFields returned.
func (p taskIssueJSON) projectFields(part metadataCollectionRange, spans []recordJSONSpan, target reflect.Value) error {
	if spans == nil {
		return p.project(part, target, 0)
	}
	selected := p.fields[target.Type()]
	for _, span := range spans {
		if !slices.Contains(selected, target.Type().Field(span.field).Name) {
			continue
		}
		if err := p.project(span.value, target.Field(span.field), 1); err != nil {
			return err
		}
	}
	return nil
}

var zzNested func(taskIssueJSON, metadataCollectionRange, reflect.Type, int) error
