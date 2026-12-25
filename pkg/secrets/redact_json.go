package secrets

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

var (
	fieldName = regexp.MustCompile(`(?i)(?:` + credentialNames + `)$`)
	// valueOpens is a text whose next word is a credential, JSON or not.
	valueOpens = regexp.MustCompile(`(?i)(?:` + credentialNames + `)["']?(?:\s*[=:]\s*|[ \t]+)$`)
)

// redactJSON hides credentials in a text that is JSON or holds some, such as
// lines of a log. Every string is read on its own, and only one that changes is
// written anew, so JSON stays valid and the rest keeps its bytes.
//
// A linear, zero-allocation scanner locates JSON values (objects, arrays, and
// top-level bare strings in multi-value JSON lines), so broken or truncated
// JSON never rescans quadratically.
func (r *Redactor) redactJSON(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 0 && strings.IndexByte("\"{[", trimmed[0]) >= 0 {
		start := strings.IndexByte(s, trimmed[0])
		if end, ok, _ := scanJSONValue(s, start); ok && strings.TrimSpace(s[end:]) == "" {
			var out strings.Builder
			out.Grow(len(s))
			out.WriteString(s[:start])
			r.redactDocument(&out, s[start:end])
			out.WriteString(s[end:])
			return out.String()
		}
	}

	var out strings.Builder
	text := 0
	// budget caps total scanned bytes linearly across malformed inputs.
	budget := 4*len(s) + 4096
	prevClosedJSON := false
	for at := 0; at < len(s) && budget > 0; at++ {
		c := s[at]
		if c != '{' && c != '[' && c != '"' {
			continue
		}
		if at > 0 {
			prev := s[at-1]
			if c == '"' {
				if strings.IndexByte(" \t\r\n", prev) < 0 {
					continue
				}
			} else if strings.IndexByte(" \t\r\n=:(", prev) < 0 {
				continue
			}
		}
		if valueOpens.MatchString(s[max(text, at-64):at]) {
			continue
		}
		immediatelyAfterJSON := prevClosedJSON && strings.TrimSpace(s[text:at]) == ""
		end, ok, scanned := scanJSONValue(s, at)
		budget -= scanned
		if !ok {
			continue
		}
		if c == '"' {
			// Only treat a bare top-level string as a JSON value when it sits
			// directly beside a JSON object or array (multi-value JSON lines),
			// separated only by whitespace, and is not a key followed by ':' or '='
			// (which must stay paired with its value for redactText).
			rest := strings.TrimLeft(s[end:], " \t\r\n")
			if len(rest) > 0 && (rest[0] == ':' || rest[0] == '=') {
				continue
			}
			nextIsContainer := len(rest) > 0 && (rest[0] == '{' || rest[0] == '[')
			if !immediatelyAfterJSON && !nextIsContainer {
				continue
			}
		} else if strings.IndexByte(s[at:end], '"') < 0 {
			continue
		}
		if out.Cap() == 0 {
			out.Grow(len(s))
		}
		out.WriteString(r.redactText(s[text:at]))
		r.redactDocument(&out, s[at:end])
		text = end
		at = end - 1
		prevClosedJSON = true
	}
	if text == 0 {
		return r.redactText(s)
	}
	out.WriteString(r.redactText(s[text:]))
	return out.String()
}

// scanJSONValue validates one JSON value starting at start in a single linear
// pass without allocating a decoder or copying the input to []byte. Returns
// (endOffset, valid, bytesScanned).
//
//nolint:gocyclo // Linear iterative JSON grammar scanner.
func scanJSONValue(s string, start int) (int, bool, int) {
	const maxDepth = 512
	type frameKind uint8
	const (
		frameObjKey frameKind = iota
		frameObjColon
		frameObjVal
		frameObjComma
		frameArrVal
		frameArrComma
	)
	var stack [maxDepth]frameKind
	depth := 0
	i := start
	skipWS := func() {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
	}
	scanString := func() bool {
		if i >= len(s) || s[i] != '"' {
			return false
		}
		i++
		for i < len(s) {
			c := s[i]
			if c == '"' {
				i++
				return true
			}
			if c < 0x20 {
				return false
			}
			if c == '\\' {
				i++
				if i >= len(s) {
					return false
				}
				switch s[i] {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					i++
				case 'u':
					if i+4 >= len(s) {
						return false
					}
					for k := 1; k <= 4; k++ {
						h := s[i+k]
						if !((h >= '0' && h <= '9') || (h >= 'a' && h <= 'f') || (h >= 'A' && h <= 'F')) {
							return false
						}
					}
					i += 5
				default:
					return false
				}
				continue
			}
			i++
		}
		return false
	}
	scanNumber := func() bool {
		if i < len(s) && s[i] == '-' {
			i++
		}
		if i >= len(s) {
			return false
		}
		if s[i] == '0' {
			i++
		} else if s[i] >= '1' && s[i] <= '9' {
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		} else {
			return false
		}
		if i < len(s) && s[i] == '.' {
			i++
			if i >= len(s) || s[i] < '0' || s[i] > '9' {
				return false
			}
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
			i++
			if i < len(s) && (s[i] == '+' || s[i] == '-') {
				i++
			}
			if i >= len(s) || s[i] < '0' || s[i] > '9' {
				return false
			}
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		return true
	}

	expectValue := true
	for {
		skipWS()
		if expectValue {
			if i >= len(s) {
				return 0, false, i - start + 1
			}
			switch s[i] {
			case '{':
				if depth >= maxDepth {
					return 0, false, i - start + 1
				}
				i++
				skipWS()
				if i < len(s) && s[i] == '}' {
					i++
					expectValue = false
				} else {
					stack[depth] = frameObjKey
					depth++
					expectValue = false
				}
			case '[':
				if depth >= maxDepth {
					return 0, false, i - start + 1
				}
				i++
				skipWS()
				if i < len(s) && s[i] == ']' {
					i++
					expectValue = false
				} else {
					stack[depth] = frameArrVal
					depth++
					expectValue = true
				}
			case '"':
				if !scanString() {
					return 0, false, i - start + 1
				}
				expectValue = false
			case 't':
				if !strings.HasPrefix(s[i:], "true") {
					return 0, false, i - start + 1
				}
				i += 4
				expectValue = false
			case 'f':
				if !strings.HasPrefix(s[i:], "false") {
					return 0, false, i - start + 1
				}
				i += 5
				expectValue = false
			case 'n':
				if !strings.HasPrefix(s[i:], "null") {
					return 0, false, i - start + 1
				}
				i += 4
				expectValue = false
			default:
				if (s[i] >= '0' && s[i] <= '9') || s[i] == '-' {
					if !scanNumber() {
						return 0, false, i - start + 1
					}
					expectValue = false
				} else {
					return 0, false, i - start + 1
				}
			}
			continue
		}

		if depth == 0 {
			return i, true, i - start
		}
		top := stack[depth-1]
		switch top {
		case frameObjKey:
			if !scanString() {
				return 0, false, i - start + 1
			}
			stack[depth-1] = frameObjColon
		case frameObjColon:
			if i >= len(s) || s[i] != ':' {
				return 0, false, i - start + 1
			}
			i++
			stack[depth-1] = frameObjComma
			expectValue = true
		case frameObjComma:
			if i >= len(s) {
				return 0, false, i - start + 1
			}
			if s[i] == ',' {
				i++
				stack[depth-1] = frameObjKey
			} else if s[i] == '}' {
				i++
				depth--
			} else {
				return 0, false, i - start + 1
			}
		case frameArrVal:
			stack[depth-1] = frameArrComma
		case frameArrComma:
			if i >= len(s) {
				return 0, false, i - start + 1
			}
			if s[i] == ',' {
				i++
				stack[depth-1] = frameArrVal
				expectValue = true
			} else if s[i] == ']' {
				i++
				depth--
			} else {
				return 0, false, i - start + 1
			}
		}
	}
}

// flagOptionNeedsValue reports a CLI option string inside a JSON array (such as
// "--password" in ["--password","x"]) whose following element is a secret.
func flagOptionNeedsValue(word string) bool {
	parts := option.FindStringSubmatch(word)
	if parts == nil || strings.Contains(word, "=") {
		return false
	}
	return (isCredentialName(parts[1]) || abbreviated.MatchString(parts[1])) && !noValue.MatchString(parts[1])
}

type bufPatch struct {
	start int
	end   int
}

// jsonFrame tracks per-container state during redactDocument so:
//   - arrays under a secret key redact all string/number elements;
//   - arrays carrying CLI flags like ["--password","x"] redact the following value;
//   - objects carrying {"name":"DB_PASSWORD","value":"x"} (in either key order,
//     including array or repeated "value" fields) record value spans in O(1) and
//     apply patches in one linear pass at the end.
type jsonFrame struct {
	isArray       bool
	secret        bool
	flagNext      bool
	currentKey    string
	namedSecret   bool
	pendingValPos int
	vals          []bufPatch
}

// redactDocument writes one valid JSON value in O(N) time.
//
//nolint:gocyclo // One linear pass over a valid JSON value.
func (r *Redactor) redactDocument(out *strings.Builder, s string) {
	var buf bytes.Buffer
	buf.Grow(len(s))
	var stack []jsonFrame
	var patches []bufPatch
	secret, inKey := false, false
	top := func() *jsonFrame {
		if len(stack) == 0 {
			return nil
		}
		return &stack[len(stack)-1]
	}
	for at := 0; at < len(s); at++ {
		switch s[at] {
		case '{', '[':
			isArr := s[at] == '['
			if parent := top(); parent != nil && !parent.isArray && parent.currentKey == "value" && !parent.namedSecret {
				parent.pendingValPos = buf.Len()
			}
			stack = append(stack, jsonFrame{isArray: isArr, secret: secret && isArr, pendingValPos: -1})
			secret = secret && isArr
			buf.WriteByte(s[at])
		case '}', ']':
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			buf.WriteByte(s[at])
			if !frame.isArray && frame.namedSecret && len(frame.vals) > 0 {
				patches = append(patches, frame.vals...)
			}
			if parent := top(); parent != nil {
				if !parent.isArray && parent.pendingValPos >= 0 {
					parent.vals = append(parent.vals, bufPatch{start: parent.pendingValPos, end: buf.Len()})
					parent.pendingValPos = -1
					parent.currentKey = ""
				}
				secret = parent.secret
			} else {
				secret = false
			}
		case '"':
			end := at + 1
			hasEscape := false
			for s[end] != '"' {
				if s[end] == '\\' {
					hasEscape = true
					end++
				}
				end++
			}
			raw := s[at : end+1]
			at = end
			var value string
			if !hasEscape {
				value = raw[1 : len(raw)-1]
			} else if json.Unmarshal([]byte(raw), &value) != nil {
				buf.WriteString(raw)
				continue
			}
			if strings.HasPrefix(strings.TrimLeft(s[end+1:], " \t\r\n"), ":") {
				secret = r.fields && fieldName.MatchString(value)
				if f := top(); f != nil && !f.isArray {
					f.currentKey = strings.ToLower(value)
					if f.currentKey == "value" && f.namedSecret {
						secret = true
					}
				}
				buf.WriteString(rewritten(raw, value, r.Redact(value)))
				continue
			}
			f := top()
			isFlagValue := false
			if f != nil && f.isArray {
				if f.flagNext {
					f.flagNext = false
					if !bareOption.MatchString(value) {
						isFlagValue = true
					}
				} else if r.fields && flagOptionNeedsValue(value) {
					f.flagNext = true
				}
			}
			if f != nil && !f.isArray {
				if (f.currentKey == "name" || f.currentKey == "key") && r.fields && fieldName.MatchString(value) && !otherName.MatchString(value) {
					f.namedSecret = true
				}
			}
			recordVal := f != nil && !f.isArray && f.currentKey == "value" && !f.namedSecret && value != ""
			valPos := buf.Len()
			opens, closes := strings.Contains(value, "-----BEGIN "), strings.Contains(value, "-----END ")
			switch {
			case value != "" && (secret || isFlagValue || r.fields && inKey && !closes):
				buf.WriteString(rewritten(raw, value, "[REDACTED]"))
			default:
				buf.WriteString(rewritten(raw, value, r.Redact(value)))
			}
			if recordVal {
				f.vals = append(f.vals, bufPatch{start: valPos, end: buf.Len()})
			}
			if f != nil && !f.isArray {
				f.currentKey = ""
				secret = f.secret
			}
			inKey = (inKey || opens && strings.Contains(value, "PRIVATE KEY-----")) && !closes
		default:
			c := s[at]
			if (c >= '0' && c <= '9') || c == '-' {
				// Consume full JSON number token.
				end := at + 1
				for end < len(s) && strings.IndexByte("0123456789.eE+-", s[end]) >= 0 {
					end++
				}
				numRaw := s[at:end]
				at = end - 1
				f := top()
				isFlagNum := f != nil && f.isArray && f.flagNext
				if isFlagNum {
					f.flagNext = false
				}
				recordVal := f != nil && !f.isArray && f.currentKey == "value" && !f.namedSecret
				valPos := buf.Len()
				if r.fields && (secret || isFlagNum) {
					buf.WriteString(`"[REDACTED]"`)
				} else {
					buf.WriteString(numRaw)
				}
				if recordVal {
					f.vals = append(f.vals, bufPatch{start: valPos, end: buf.Len()})
				}
				if f != nil && !f.isArray {
					f.currentKey = ""
					secret = f.secret
				}
				continue
			}
			if c == ',' {
				if f := top(); f != nil && !f.isArray {
					f.currentKey = ""
					secret = f.secret
				}
			}
			buf.WriteByte(c)
		}
	}
	if len(patches) == 0 {
		out.Write(buf.Bytes())
		return
	}
	// Apply recorded value-before-name patches in a single linear pass.
	// Patches from nested objects close inside outer ones, so sort by start
	// ascending (longest span first on ties) and skip spans inside an earlier patch.
	raw := buf.Bytes()
	sortPatches(patches)
	cursor := 0
	for _, p := range patches {
		if p.start < cursor || p.end <= p.start || p.end > len(raw) {
			continue
		}
		out.Write(raw[cursor:p.start])
		out.WriteString(`"[REDACTED]"`)
		cursor = p.end
	}
	out.Write(raw[cursor:])
}

func sortPatches(patches []bufPatch) {
	// Insertion sort is already O(N) when patches arrive nearly ordered, and
	// standard slices.SortFunc guarantees O(N log N) worst-case.
	for i := 1; i < len(patches); i++ {
		if patches[i].start < patches[i-1].start || (patches[i].start == patches[i-1].start && patches[i].end > patches[i-1].end) {
			// Fall back to O(N log N) merge/heapsort only when actually out of order.
			sortPatchesSlow(patches)
			return
		}
	}
}

func sortPatchesSlow(patches []bufPatch) {
	// Heapsort in place: zero allocations, O(N log N) worst case.
	less := func(a, b bufPatch) bool {
		if a.start != b.start {
			return a.start < b.start
		}
		return a.end > b.end
	}
	sift := func(lo, hi int) {
		root := lo
		for {
			child := 2*root + 1
			if child >= hi {
				return
			}
			if child+1 < hi && less(patches[child], patches[child+1]) {
				child++
			}
			if !less(patches[root], patches[child]) {
				return
			}
			patches[root], patches[child] = patches[child], patches[root]
			root = child
		}
	}
	n := len(patches)
	for i := (n - 2) / 2; i >= 0; i-- {
		sift(i, n)
	}
	for end := n - 1; end > 0; end-- {
		patches[0], patches[end] = patches[end], patches[0]
		sift(0, end)
	}
}

// rewritten is a JSON string with a new value, or as it stands when that is the
// same.
func rewritten(raw, value, clean string) string {
	if clean == value {
		return raw
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(clean) != nil {
		return `"[REDACTED]"`
	}
	return strings.TrimSuffix(out.String(), "\n")
}
