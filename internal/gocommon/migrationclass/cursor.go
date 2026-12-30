package migrationclass

import (
	"regexp"
	"strings"
)

// cursor walks the tokens of one statement.
type cursor struct {
	tokens []token
	at     int
}

func newCursor(tokens []token) *cursor { return &cursor{tokens: tokens} }

func (c *cursor) done() bool { return c.at >= len(c.tokens) }

func (c *cursor) peek() token {
	if c.done() {
		return token{kind: tokPunct}
	}
	return c.tokens[c.at]
}

func (c *cursor) next() token {
	t := c.peek()
	if !c.done() {
		c.at++
	}
	return t
}

func (c *cursor) peekWord(word string) bool { return c.peek().is(word) }

func (c *cursor) peekPunct(p string) bool { return !c.done() && c.peek().isPunct(p) }

// words consumes the exact word sequence, or nothing.
func (c *cursor) words(sequence ...string) bool {
	if c.at+len(sequence) > len(c.tokens) {
		return false
	}
	for i, word := range sequence {
		if !c.tokens[c.at+i].is(word) {
			return false
		}
	}
	c.at += len(sequence)
	return true
}

func (c *cursor) punct(p string) bool {
	if c.peekPunct(p) {
		c.at++
		return true
	}
	return false
}

// objectName is a possibly qualified name as canonical parts: an unquoted
// part lower-cased, a quoted part kept quoted unless it reads the same
// unquoted, so two different PostgreSQL names never compare equal.
type objectName struct{ parts []string }

// relation is the name exactly as written: "x" and "public.x" stay apart,
// because the search path can resolve "x" to another schema.
func (n objectName) relation() string { return strings.Join(n.parts, ".") }

// catalogName reports a name that can resolve to a pg_catalog relation, which
// the search path finds before any created table, or that lives in a pg_
// schema such as pg_temp, which the migration session searches first.
func (n objectName) catalogName() bool {
	for _, part := range n.parts {
		if strings.HasPrefix(strings.Trim(part, `"`), "pg_") {
			return true
		}
	}
	return false
}

func (n objectName) last() string { return n.parts[len(n.parts)-1] }

var plainIdentifier = regexp.MustCompile(`^[a-z_][a-z0-9_$]*$`)

// canonicalPart renders one identifier token as PostgreSQL resolves it.
func canonicalPart(t token) (string, bool) {
	switch {
	case t.kind == tokWord, t.kind == tokQuoted && plainIdentifier.MatchString(t.text):
		return t.text, true
	case t.kind == tokQuoted:
		return `"` + strings.ReplaceAll(t.text, `"`, `""`) + `"`, true
	}
	return "", false
}

// bareName renders one name part as PostgreSQL stores it, folded to lower
// case so that two spellings that may be one object compare equal.
func bareName(part string) string {
	return clipIdentifier(strings.ToLower(strings.Trim(part, `"`)))
}

// tooLong reports a name part PostgreSQL would truncate.
func tooLong(name objectName) bool {
	for _, part := range name.parts {
		if len(strings.Trim(part, `"`)) > MaxIdentifierBytes {
			return true
		}
	}
	return false
}

func (c *cursor) object() (objectName, bool) {
	var name objectName
	for {
		part, ok := canonicalPart(c.peek())
		if c.done() || !ok {
			return objectName{}, false
		}
		c.at++
		name.parts = append(name.parts, part)
		if !c.punct(".") {
			return name, true
		}
	}
}

// group consumes a parenthesized group and returns its inner tokens.
func (c *cursor) group() ([]token, bool) {
	if !c.punct("(") {
		return nil, false
	}
	start, depth := c.at, 1
	for !c.done() {
		switch t := c.next(); {
		case t.isPunct("("):
			depth++
		case t.isPunct(")"):
			depth--
			if depth == 0 {
				return c.tokens[start : c.at-1], true
			}
		}
	}
	return nil, false
}

func (c *cursor) rest() []token { return c.tokens[c.at:] }

func opens(t token) bool  { return t.isPunct("(") || t.isPunct("[") }
func closes(t token) bool { return t.isPunct(")") || t.isPunct("]") }

// splitTop splits tokens on top-level commas.
func splitTop(tokens []token) [][]token {
	var parts [][]token
	depth, start := 0, 0
	for i, t := range tokens {
		switch {
		case opens(t):
			depth++
		case closes(t):
			depth--
		case depth == 0 && t.isPunct(","):
			parts = append(parts, tokens[start:i])
			start = i + 1
		}
	}
	return append(parts, tokens[start:])
}

// splitTopWord splits tokens on a top-level word.
func splitTopWord(tokens []token, word string) [][]token {
	var parts [][]token
	for {
		at := topWord(tokens, word)
		if at < 0 {
			return append(parts, tokens)
		}
		parts = append(parts, tokens[:at])
		tokens = tokens[at+1:]
	}
}

// topWord returns the index of the first top-level unqualified word among
// words, or -1.
func topWord(tokens []token, words ...string) int {
	depth := 0
	for i, t := range tokens {
		switch {
		case opens(t):
			depth++
		case closes(t):
			depth--
		case depth == 0 && t.kind == tokWord && (i == 0 || !tokens[i-1].isPunct(".")):
			for _, word := range words {
				if t.text == word {
					return i
				}
			}
		}
	}
	return -1
}

// unwrap removes parentheses that enclose the whole expression.
func unwrap(tokens []token) []token {
	for len(tokens) >= 2 && tokens[0].isPunct("(") {
		c := newCursor(tokens)
		inner, ok := c.group()
		if !ok || !c.done() {
			break
		}
		tokens = inner
	}
	return tokens
}

func setOf(words ...string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, word := range words {
		set[word] = true
	}
	return set
}

func hasWordPair(tokens []token, first, second string) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i].is(first) && tokens[i+1].is(second) {
			return true
		}
	}
	return false
}

func hasGroup(tokens []token) bool {
	for _, t := range tokens {
		if t.isPunct("(") {
			return true
		}
	}
	return false
}
