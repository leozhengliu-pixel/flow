// Package utf16 provides UTF-16 code-unit length and offset helpers
// over Go's UTF-8 strings. JS Yjs and the V1 wire format speak UTF-16
// natively (Item.Len, Text indices, split offsets are all UTF-16
// units); we store strings as Go-idiomatic UTF-8 and convert at the
// boundary.
//
// See docs/yrs-port-notes/types-text.md gotcha 1: Item.Len is always
// UTF-16 code units; misreading it as bytes diverges from the JS
// peer on the first non-BMP character.
package utf16

import (
	"encoding/binary"
	"unicode/utf8"

	"flow/api/internal/boundedcrdt/internal/meter"
)

const scanBlockBytes = 16 << 10

func asciiWord(s string) bool {
	return binary.LittleEndian.Uint64([]byte(s))&0x8080808080808080 == 0
}

// Replacement is the Unicode REPLACEMENT CHARACTER (U+FFFD) used by
// SplitAt when the requested split lands inside a surrogate pair.
const Replacement = "�"

// Length returns the number of UTF-16 code units required to encode s.
// ASCII chars and BMP chars contribute 1; non-BMP chars (e.g. emoji)
// contribute 2 (a surrogate pair).
//
// Equivalent to JS `s.length` for the same string.
func Length(mc *meter.Meter, s string) uint64 {
	mc.Enter()
	defer mc.Leave()

	var n uint64
	for i := 0; i < len(s); {
		end := i + min(scanBlockBytes, len(s)-i)
		mc.Reserve(uint64(end-i+7) / 8)
		for i < end {
			if i+8 <= end && asciiWord(s[i:i+8]) {
				i += 8
				n += 8
				continue
			}
			r, size := utf8.DecodeRuneInString(s[i:])
			i += size
			n++
			if r > 0xFFFF {
				n++
			}
		}
	}
	return n
}

// ByteOffset returns the byte index in s that corresponds to the
// given UTF-16 code unit offset.
//
// ok=true: the offset lands cleanly between two characters.
// ok=false: the offset is interior to a surrogate pair, i.e. the
//
//	caller asked to split a non-BMP character. In that case
//	byteIdx is the byte boundary AFTER the straddled char,
//	matching yrs's silent round-up. SplitAt below uses this
//	signal to apply U+FFFD replacement.
//
// Offsets past the end of s (in UTF-16 units) clip to len(s) with
// ok=true.
func ByteOffset(mc *meter.Meter, s string, utf16Offset uint64) (byteIdx int, ok bool) {
	mc.Enter()
	defer mc.Leave()

	if utf16Offset == 0 {
		return 0, true
	}
	var u uint64
	for byteIdx < len(s) {
		end := byteIdx + min(scanBlockBytes, len(s)-byteIdx)
		mc.Reserve(uint64(end-byteIdx+7) / 8)
		for byteIdx < end {
			if byteIdx+8 <= end && utf16Offset-u >= 8 && asciiWord(s[byteIdx:byteIdx+8]) {
				byteIdx += 8
				u += 8
			} else {
				r, size := utf8.DecodeRuneInString(s[byteIdx:])
				if r > 0xFFFF {
					u++
					if u == utf16Offset {
						return byteIdx + size, false
					}
				}
				u++
				byteIdx += size
			}
			if u == utf16Offset {
				return byteIdx, true
			}
		}
	}
	// Past end of string.
	return len(s), true
}

// SplitAt splits s at the given UTF-16 code unit offset. Returns
// (left, right) such that Length(left) + Length(right) == Length(s)
// in the clean case.
//
// If the offset lands inside a surrogate pair, both halves' boundary
// chars are replaced with U+FFFD (matching JS Yjs behaviour;
// docs/yrs-port-notes/types-text.md gotcha 3 — yrs's no-op silently
// produces an orphan low surrogate). The replaced chars consume the
// same UTF-16 budget (1 unit each), so total Length is preserved.
func SplitAt(mc *meter.Meter, s string, utf16Offset uint64) (left, right string) {
	mc.Enter()
	defer mc.Leave()

	byteIdx, ok := ByteOffset(mc, s, utf16Offset)
	if ok {
		return s[:byteIdx], s[byteIdx:]
	}
	// Surrogate-pair split. The straddled char occupies
	// s[byteIdx-prevSize:byteIdx] (4 UTF-8 bytes, 2 UTF-16 units).
	// Replace it with U+FFFD on each side: left half's tail goes to
	// U+FFFD, right half's head goes to U+FFFD.
	_, prevSize := utf8.DecodeLastRuneInString(s[:byteIdx])
	return meter.Concat(mc, s[:byteIdx-prevSize], Replacement), meter.Concat(mc, Replacement, s[byteIdx:])
}

// ValidString returns s with each byte that does not start a valid UTF-8
// sequence replaced by U+FFFD, and s itself when it is valid. Length counts
// each such byte as one UTF-16 unit, and so does U+FFFD, so a UTF-16 index
// into s points at the same place in the result. (A lenient WHATWG decoder
// replaces a maximal invalid subpart with one U+FFFD instead, which would
// move the indexes.) Strings that ygo writes to the wire go through this
// at the API, before they become part of an item: lib0 rejects invalid
// UTF-8, and bytes cannot be replaced once an item holds them.
func ValidString(mc *meter.Meter, s string) string {
	mc.Enter()
	defer mc.Leave()

	if utf8.ValidString(s) {
		return s
	}
	out := meter.MakeSlice[[]byte, byte](mc, uint64(0), uint64(len(s)+8))
	for i := 0; i < len(s); {
		mc.Step()

		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			out = meter.AppendString(mc, out, Replacement)
		} else {
			out = meter.AppendString(mc, out, s[i:i+size])
		}
		i += size
	}
	return meter.ToString(mc, out)
}
