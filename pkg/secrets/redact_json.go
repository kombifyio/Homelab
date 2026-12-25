package secrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// maxJSONWork bounds the characters read again and again in search of JSON, as a
// multiple of the text. What is left then is read as text.
const maxJSONWork = 4

// failedRead is what an attempt costs that finds no JSON, on top of its length.
const failedRead = 256

// minJSONWork lets a short line fail a few times, too: a log line often begins
// with words in brackets, such as "[INFO] [db]".
const minJSONWork = 64 * failedRead

var (
	fieldName = regexp.MustCompile(`(?i)(?:` + credentialNames + `)$`)
	// valueOpens is a text whose next word is a credential, JSON or not.
	valueOpens = regexp.MustCompile(`(?i)(?:` + credentialNames + `)["']?(?:\s*[=:]\s*|[ \t]+)$`)
)

// redactJSON hides credentials in a text that is JSON or holds some, such as
// lines of a log. Every string is read on its own, and only one that changes is
// written anew, so JSON stays valid and the rest keeps its bytes.
func (r *Redactor) redactJSON(s string) string {
	var out strings.Builder
	if strings.IndexByte("\"{[", strings.TrimLeft(s, " \t\r\n")[0]) >= 0 && json.Valid([]byte(s)) {
		r.redactDocument(&out, s)
		return out.String()
	}
	text, work := 0, minJSONWork+maxJSONWork*len(s)
	for at := 0; at < len(s) && work > 0; at++ {
		if s[at] != '{' && s[at] != '[' || at > 0 && strings.IndexByte(" \t\r\n=:(", s[at-1]) < 0 || valueOpens.MatchString(s[max(text, at-64):at]) {
			continue
		}
		size, read := jsonSize(s[at:])
		work -= read
		if size == 0 {
			work -= failedRead
		}
		if size == 0 || strings.IndexByte(s[at:at+size], '"') < 0 {
			continue
		}
		out.WriteString(r.redactText(s[text:at]))
		r.redactDocument(&out, s[at:at+size])
		text = at + size
		at = text - 1
	}
	if text == 0 {
		return r.redactText(s)
	}
	out.WriteString(r.redactText(s[text:]))
	return out.String()
}

// jsonSize is the length of the JSON value a text begins with, or 0, and how much
// of the text it took to say so.
func jsonSize(s string) (size, read int) {
	var value json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(s))
	if err := decoder.Decode(&value); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return 0, int(syntax.Offset)
		}
		return 0, len(s)
	}
	return int(decoder.InputOffset()), len(value)
}

// redactDocument writes one JSON value. The strings of an array under the name of
// a credential are credentials as well, and so is every string between the two
// ends of a private key that is stored line by line.
//
//nolint:gocyclo // One pass over a JSON value.
func (r *Redactor) redactDocument(out *strings.Builder, s string) {
	var outer []bool
	secret, inKey := false, false
	for at := 0; at < len(s); at++ {
		switch s[at] {
		case '{', '[':
			outer = append(outer, secret)
			secret = secret && s[at] == '['
		case '}', ']':
			secret, outer = outer[len(outer)-1], outer[:len(outer)-1]
		case '"':
			end := at + 1
			for s[end] != '"' {
				if s[end] == '\\' {
					end++
				}
				end++
			}
			raw := s[at : end+1]
			at = end
			var value string
			if json.Unmarshal([]byte(raw), &value) != nil {
				out.WriteString(raw)
				continue
			}
			if strings.HasPrefix(strings.TrimLeft(s[end+1:], " \t\r\n"), ":") {
				secret = r.fields && fieldName.MatchString(value)
				out.WriteString(rewritten(raw, value, r.Redact(value)))
				continue
			}
			opens, closes := strings.Contains(value, "-----BEGIN "), strings.Contains(value, "-----END ")
			switch {
			case value != "" && (secret || r.fields && inKey && !closes):
				out.WriteString(rewritten(raw, value, "[REDACTED]"))
			default:
				out.WriteString(rewritten(raw, value, r.Redact(value)))
			}
			inKey = (inKey || opens && strings.Contains(value, "PRIVATE KEY-----")) && !closes
			continue
		}
		out.WriteByte(s[at])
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
