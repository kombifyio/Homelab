// Package stackkitdecision is the producer side of the platform's signed
// decision receipt for a destructive StackKits operation (platform-8f0n2.20).
//
// Homelab is the decision ledger's only filer. It files the exact binding a
// StackKits node recomputes before the operation's first effect, reads the
// signed receipt back, checks what it can before anything is dispatched, and
// rebuilds the compact JWS the node verifies and spends. The node stays the
// authority that verifies and spends the receipt.
//
// The binding is defined once, in the StackKits consumer's
// docs/DECISION-RECEIPTS.md section "Binding definition". Homelab cannot
// import that package (another module, an internal path), so this package
// builds the same bytes itself; its tests pin them to the consumer's vectors.
package stackkitdecision

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxSafeInteger is the largest integer JSON.stringify prints without a
// fractional part. The ledger's canonical form accepts safe integers only.
const maxSafeInteger = 9007199254740991

// canonicalJSON renders a value in the ledger's canonicalDecisionJson form:
// object members sorted by UTF-16 code unit, strings escaped exactly as
// JSON.stringify escapes them, safe integers only, no whitespace. It is the
// same writer as the consumer's internal/crypto/decisionreceipt/canonical.go.
func canonicalJSON(value any) (string, error) {
	var out strings.Builder
	out.Grow(256)
	if err := writeCanonicalValue(&out, value); err != nil {
		return "", err
	}
	return out.String(), nil
}

func writeCanonicalInt(out *strings.Builder, v int64) {
	var buf [24]byte
	out.Write(strconv.AppendInt(buf[:0], v, 10))
}

func writeCanonicalValue(out *strings.Builder, value any) error {
	switch typed := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		if typed {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case string:
		return writeCanonicalString(out, typed)
	case int:
		writeCanonicalInt(out, int64(typed))
	case int64:
		writeCanonicalInt(out, typed)
	case json.Number:
		// A receipt read back from the ledger is decoded with UseNumber, so its
		// integers keep their exact value.
		parsed, err := strconv.ParseInt(typed.String(), 10, 64)
		if err != nil || parsed > maxSafeInteger || parsed < -maxSafeInteger {
			return fmt.Errorf("canonical JSON accepts safe integers only")
		}
		writeCanonicalInt(out, parsed)
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || typed != math.Trunc(typed) || math.Abs(typed) > maxSafeInteger {
			return fmt.Errorf("canonical JSON accepts safe integers only")
		}
		writeCanonicalInt(out, int64(typed))
	case []any:
		out.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonicalValue(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(left, right int) bool { return lessUTF16(keys[left], keys[right]) })
		out.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonicalString(out, key); err != nil {
				return err
			}
			out.WriteByte(':')
			if err := writeCanonicalValue(out, typed[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return fmt.Errorf("canonical JSON rejects %T", value)
	}
	return nil
}

const canonicalHexDigits = "0123456789abcdef"

// writeCanonicalString escapes a string exactly as JSON.stringify does: the
// short escapes for the control characters JSON.stringify names, \u00xx for
// every other control character, and every other code unit verbatim. Go's
// encoding/json differs (it writes \u0008 and \u000c, and it escapes U+2028
// and U+2029), so it cannot produce the ledger's bytes.
func writeCanonicalString(out *strings.Builder, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("canonical JSON rejects malformed UTF-8")
	}
	out.WriteByte('"')
	start := 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		if start < i {
			out.WriteString(value[start:i])
		}
		switch c {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			var esc [6]byte
			esc[0], esc[1], esc[2], esc[3] = '\\', 'u', '0', '0'
			esc[4] = canonicalHexDigits[c>>4]
			esc[5] = canonicalHexDigits[c&0x0f]
			out.Write(esc[:])
		}
		start = i + 1
	}
	if start < len(value) {
		out.WriteString(value[start:])
	}
	out.WriteByte('"')
	return nil
}

// lessUTF16 compares two strings by UTF-16 code unit, the order the ledger's
// Object.keys().sort() uses. It differs from Go's byte order for code points
// above U+FFFF, so it decodes code points into UTF-16 units without heap
// allocations.
func lessUTF16(left, right string) bool {
	if left == right {
		return false
	}
	li, ri := 0, 0
	for li < len(left) && ri < len(right) {
		lb, rb := left[li], right[ri]
		if lb < 0x80 && rb < 0x80 {
			if lb != rb {
				return lb < rb
			}
			li++
			ri++
			continue
		}
		return lessUTF16Slow(left[li:], right[ri:])
	}
	return len(left) < len(right)
}

func nextUTF16Unit(s string, pos int, pending uint16) (unit uint16, nextPos int, nextPending uint16, ok bool) {
	if pending != 0 {
		return pending, pos, 0, true
	}
	if pos >= len(s) {
		return 0, pos, 0, false
	}
	r, size := utf8.DecodeRuneInString(s[pos:])
	pos += size
	if r < 0x10000 {
		// #nosec G115 -- r comes from utf8.DecodeRuneInString (never negative, RuneError is U+FFFD) and is below 0x10000 here, so it fits uint16.
		return uint16(r), pos, 0, true
	}
	// utf16.EncodeRune returns a valid surrogate pair (U+D800..U+DFFF), both of which fit uint16.
	r1, r2 := utf16.EncodeRune(r)
	// #nosec G115 -- surrogate code units are in U+D800..U+DFFF, see above.
	return uint16(r1), pos, uint16(r2), true
}

func lessUTF16Slow(left, right string) bool {
	var li, ri int
	var lPend, rPend uint16
	for {
		lu, nli, nlp, lok := nextUTF16Unit(left, li, lPend)
		ru, nri, nrp, rok := nextUTF16Unit(right, ri, rPend)
		if !lok || !rok {
			return !lok && rok
		}
		if lu != ru {
			return lu < ru
		}
		li, lPend = nli, nlp
		ri, rPend = nri, nrp
	}
}
