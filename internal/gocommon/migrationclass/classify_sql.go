package migrationclass

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

func isConcurrentIndex(s statement) bool {
	c := newCursor(s.tokens)
	if !c.words("create") {
		return false
	}
	c.words("unique")
	return c.words("index", "concurrently")
}

// concurrentIndex admits a lone named, non-unique CREATE INDEX CONCURRENTLY of
// plain columns with a simple predicate. An expression could fail on a row
// the running code writes later, so the index would reject that write.
func concurrentIndex(s *statement) (string, *refusal) {
	c := newCursor(s.tokens)
	c.words("create")
	if c.words("unique") {
		return "", refuse("unique_index_on_existing_table", s, "a unique index on an existing table can fail on existing rows and narrows writes")
	}
	c.words("index", "concurrently")
	c.words("if", "not", "exists")
	if c.peekWord("on") {
		return "", refuse("index_name_missing", s, "CREATE INDEX CONCURRENTLY needs an explicit name for the invalid-index readback")
	}
	name, ok := c.object()
	if !ok || !c.words("on") {
		return "", refuse("unparseable", s, "unreadable CREATE INDEX")
	}
	c.words("only")
	if _, ok := c.object(); !ok {
		return "", refuse("unparseable", s, "unreadable index table")
	}
	if !plainIndex(c) {
		return "", refuse("index_expression", s, "a concurrent index on an existing table indexes plain columns with a predicate of column comparisons; an expression can reject later writes")
	}
	return name.relation(), nil
}

var indexMethods = setOf("btree", "hash", "gist", "spgist", "gin", "brin")

// plainIndex reads [USING method] (column [opclass] [ASC|DESC] [NULLS
// FIRST|LAST], ...) [INCLUDE (column, ...)] [WHERE comparison AND ...].
func plainIndex(c *cursor) bool {
	if c.words("using") && !indexMethods[c.next().text] {
		return false
	}
	columns, ok := c.group()
	if !ok || !indexColumns(columns) {
		return false
	}
	if c.words("include") {
		included, ok := c.group()
		if !ok || !indexColumns(included) {
			return false
		}
	}
	if c.done() {
		return true
	}
	if !c.words("where") {
		return false
	}
	for _, conjunct := range splitTopWord(c.rest(), "and") {
		if !columnComparison(conjunct) {
			return false
		}
	}
	return true
}

func indexColumns(tokens []token) bool {
	for _, element := range splitTop(tokens) {
		e := newCursor(element)
		if _, ok := canonicalPart(e.next()); !ok {
			return false
		}
		if t := e.peek(); t.kind == tokWord && !t.is("asc") && !t.is("desc") && !t.is("nulls") {
			e.next()
		}
		if !e.words("asc") {
			e.words("desc")
		}
		if !e.words("nulls", "first") {
			e.words("nulls", "last")
		}
		if !e.done() {
			return false
		}
	}
	return true
}

// columnComparison admits "column IS [NOT] NULL" and "column <op> literal".
func columnComparison(tokens []token) bool {
	c := newCursor(tokens)
	if _, ok := canonicalPart(c.next()); !ok {
		return false
	}
	if c.words("is") {
		c.words("not")
		return c.words("null") && c.done()
	}
	operator := ""
	for !c.done() && c.peek().kind == tokPunct && strings.Contains("=<>!", c.peek().text) && len(operator) < 2 {
		operator += c.next().text
	}
	switch operator {
	case "=", "<>", "!=", "<", ">", "<=", ">=":
	default:
		return false
	}
	isNull, ok := defaultValue(c.rest())
	return ok && !isNull
}

// setLocal admits SET LOCAL lock_timeout and statement_timeout with a
// bounded value and names the setting.
func setLocal(s *statement) (string, *refusal) {
	c := newCursor(s.tokens)
	c.words("set")
	if !c.words("local") {
		return "", refuse("not_on_allowlist", s, "a session SET outlives the migration; only SET LOCAL timeouts are allowed")
	}
	setting := c.next()
	limit := 0.0
	switch {
	case setting.is("lock_timeout"):
		limit = MaxLockTimeoutMillis
	case setting.is("statement_timeout"):
		limit = MaxStatementTimeoutMillis
	default:
		return "", refuse("not_on_allowlist", s, "only SET LOCAL lock_timeout and statement_timeout are allowed")
	}
	if !c.punct("=") && !c.words("to") {
		return "", refuse("unparseable", s, "unreadable SET LOCAL")
	}
	millis, ok := durationMillis(c.next())
	if !c.done() || !ok || millis < 1 || millis > limit {
		return "", refuse("timeout_value", s, "%s needs one value from 1ms to %.0fms", setting.text, limit)
	}
	return setting.text, nil
}

var (
	timeoutValue = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*(us|ms|s|min|h|d)?$`)
	timeoutUnits = map[string]float64{"us": 0.001, "": 1, "ms": 1, "s": 1000, "min": 60_000, "h": 3_600_000, "d": 86_400_000}
)

// durationMillis reads a timeout value as PostgreSQL does: a bare number is
// milliseconds.
func durationMillis(value token) (float64, bool) {
	text := value.text
	switch value.kind {
	case tokString:
		if !strings.HasPrefix(text, "'") {
			return 0, false
		}
		text = strings.TrimSpace(strings.Trim(text, "'"))
	case tokNumber:
	default:
		return 0, false
	}
	match := timeoutValue.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	number, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0, false
	}
	return number * timeoutUnits[match[2]], true
}

const historyName = `((?:"[^"]+"|[a-z_][a-z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-z_][a-z0-9_$]*)){0,2})`

var (
	routineMention  = regexp.MustCompile(`\b(?:function|procedure|routine|aggregate)\s+(?:if\s+exists\s+)?` + historyName + `\s*\(`)
	relationMention = regexp.MustCompile(`\b(?:create\s+(?:or\s+replace\s+)?(?:(?:global|local)\s+)?(?:temp\s+|temporary\s+|unlogged\s+|recursive\s+)?` +
		`(?:table|view|materialized\s+view|sequence|type|domain|foreign\s+table)|into)\s+(?:if\s+not\s+exists\s+)?` + historyName)
	renameMention = regexp.MustCompile(`\brename\s+to\s+` + historyName)
)

// relationKinds are the objects whose names a new table could shadow or
// collide with.
var relationKinds = setOf("table", "view", "sequence", "type", "domain")

// historyNames returns the lower-cased bare names, truncated as PostgreSQL
// truncates identifiers, of every function, procedure, routine or aggregate
// (routines) and every table, view, sequence or type (relations) a migration
// body mentions; a name something is renamed to counts as both. It reads them
// by tokens (comments cannot split a mention) and by raw text (mentions inside
// strings and function bodies count too), so an overload or a shadow of an
// existing name is never mistaken for a new object. complete is false when
// the body cannot be read, so the names may be missing some. A name built at
// run time (EXECUTE format(...)) stays invisible.
func historyNames(body string) (routines, relations []string, complete bool) {
	lower := strings.ToLower(body)
	for _, mention := range []struct {
		pattern *regexp.Regexp
		lists   []*[]string
	}{
		{routineMention, []*[]string{&routines}},
		{relationMention, []*[]string{&relations}},
		{renameMention, []*[]string{&routines, &relations}},
	} {
		for _, match := range mention.pattern.FindAllStringSubmatch(lower, -1) {
			parts := strings.Split(match[1], ".")
			for _, list := range mention.lists {
				*list = append(*list, clipIdentifier(strings.Trim(strings.TrimSpace(parts[len(parts)-1]), `"`)))
			}
		}
	}
	statements, err := lexHistory(body)
	if err != nil {
		return routines, relations, false
	}
	for _, s := range statements {
		for i := range s.tokens {
			routine, relation := historyMention(s.tokens, i)
			if routine != "" {
				routines = append(routines, routine)
			}
			if relation != "" {
				relations = append(relations, relation)
			}
		}
	}
	return routines, relations, true
}

// historyMention reads the routine or relation a statement names at token i:
// FUNCTION|PROCEDURE|ROUTINE|AGGREGATE name (, CREATE ... TABLE|VIEW|SEQUENCE|
// TYPE|DOMAIN name, INTO name, or RENAME TO name (both).
func historyMention(tokens []token, i int) (routine, relation string) {
	t, c := tokens[i], &cursor{tokens: tokens, at: i + 1}
	switch {
	case t.is("function"), t.is("procedure"), t.is("routine"), t.is("aggregate"):
		c.words("if", "exists")
		if name, ok := c.object(); ok && c.peekPunct("(") {
			return historyBare(name), ""
		}
	case t.is("create"):
		return "", createdRelation(c)
	case t.is("into"):
		skipWords(c, "temp", "temporary", "unlogged", "table")
		if name, ok := c.object(); ok {
			return "", historyBare(name)
		}
	case t.is("rename") && c.words("to"):
		if name, ok := c.object(); ok {
			return historyBare(name), historyBare(name)
		}
	}
	return "", ""
}

// createdRelation reads the relation a CREATE statement names after its
// modifiers, or "".
func createdRelation(c *cursor) string {
	c.words("or", "replace")
	skipWords(c, "global", "local", "temp", "temporary", "unlogged", "recursive", "materialized", "foreign")
	if t := c.peek(); t.kind != tokWord || !relationKinds[t.text] {
		return ""
	}
	c.next()
	c.words("if", "not", "exists")
	if name, ok := c.object(); ok {
		return historyBare(name)
	}
	return ""
}

// skipWords consumes any run of the given words.
func skipWords(c *cursor, words ...string) {
	for slices.ContainsFunc(words, func(word string) bool { return c.words(word) }) {
	}
}

func historyBare(name objectName) string {
	return clipIdentifier(strings.ToLower(strings.Trim(name.last(), `"`)))
}

// clipIdentifier truncates a name to MaxIdentifierBytes on a character
// boundary, as PostgreSQL does with a UTF-8 database.
func clipIdentifier(name string) string {
	if len(name) <= MaxIdentifierBytes {
		return name
	}
	end := MaxIdentifierBytes
	for end > 0 && !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end]
}

func abbreviate(source string) string {
	const limit = 200
	if len(source) <= limit {
		return source
	}
	return source[:limit] + "..."
}
