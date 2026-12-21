package ews

import (
	"bytes"
	"regexp"
	"strconv"
	"unicode/utf8"
)

// legalXMLChar reports whether r is allowed in an XML 1.0 document:
// #x9 | #xA | #xD | [#x20-#xD7FF] | [#xE000-#xFFFD] | [#x10000-#x10FFFF].
func legalXMLChar(r rune) bool {
	return r == 0x9 || r == 0xA || r == 0xD ||
		(r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

var reCharRef = regexp.MustCompile(`&#(?:[xX]([0-9a-fA-F]+)|([0-9]+));`)

const replacementChar = "\uFFFD"

// sanitizeXML replaces characters that XML 1.0 forbids — raw (e.g. U+0001 in a
// mail body), as invalid UTF-8, or as a numeric reference like &#x1; — with
// U+FFFD. Exchange happily serves such bodies, and encoding/xml rejects the
// whole response ("illegal character code U+0001"), so without this one bad
// mail fails every page that contains it. Legal input is returned unchanged.
func sanitizeXML(b []byte) []byte {
	out := b
	if i := firstIllegal(b); i >= 0 {
		var buf bytes.Buffer
		buf.Grow(len(b) + 16)
		buf.Write(b[:i])
		for j := i; j < len(b); {
			r, size := utf8.DecodeRune(b[j:])
			if (r == utf8.RuneError && size <= 1) || !legalXMLChar(r) {
				buf.WriteString(replacementChar)
			} else {
				buf.Write(b[j : j+size])
			}
			j += size
		}
		out = buf.Bytes()
	}
	if !bytes.Contains(out, []byte("&#")) {
		return out
	}
	return reCharRef.ReplaceAllFunc(out, func(m []byte) []byte {
		sub := reCharRef.FindSubmatch(m)
		var v uint64
		var err error
		if len(sub[1]) > 0 {
			v, err = strconv.ParseUint(string(sub[1]), 16, 32)
		} else {
			v, err = strconv.ParseUint(string(sub[2]), 10, 32)
		}
		if err != nil || v > utf8.MaxRune || !legalXMLChar(rune(v)) {
			return []byte(replacementChar)
		}
		return m
	})
}

// firstIllegal is the byte offset of the first illegal character, or -1.
func firstIllegal(b []byte) int {
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			if c < 0x20 && c != 0x9 && c != 0xA && c != 0xD {
				return i
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if (r == utf8.RuneError && size <= 1) || !legalXMLChar(r) {
			return i
		}
		i += size
	}
	return -1
}
